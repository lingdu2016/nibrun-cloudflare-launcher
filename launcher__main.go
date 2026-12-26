// 按需启动器:访问时启动,闲置停止,内存超限时停掉最久没用的组。
package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/template"
	"time"
)

type Config struct {
	ListenDefault string `json:"listenDefault"`
	ControlPort   int    `json:"controlPort"` // 仅本机可访问的控制入口(备份时暂停项目),默认 14500
	SharedDir     string `json:"sharedDir"`
	// 这些路径由启动器直接回复一段"自我注销"的 Service Worker 脚本。
	// ntfy 的网页端总会在 /sw.js 注册一个管辖整个站点的 Service Worker,
	// 会让根路径上别的项目(如 Slash)的页面被替换成 ntfy。
	KillServiceWorkers []string          `json:"killServiceWorkers"`
	Defaults           map[string]string `json:"defaults"`
	Limits             struct {
		TotalMB              int  `json:"totalMB"`
		IdleSeconds          int  `json:"idleSeconds"`
		StartTimeoutSeconds  int  `json:"startTimeoutSeconds"`
		StopGraceSeconds     int  `json:"stopGraceSeconds"`
		CrashLimit           int  `json:"crashLimit"`
		CrashWindowSeconds   int  `json:"crashWindowSeconds"`
		CrashCooldownSeconds int  `json:"crashCooldownSeconds"`
		AllowSingleOverLimit bool `json:"allowSingleOverLimit"`
	} `json:"limits"`
	Groups map[string]struct {
		MemoryMB int `json:"memoryMB"`
	} `json:"groups"`
	Projects []*Service `json:"projects"`
}

type CronJob struct {
	Schedule string            `json:"schedule"` // 标准五段 Cron 表达式
	Bin      string            `json:"bin"`      // 可选;相对路径以 apps/<项目名>/ 为基准
	Args     []string          `json:"args"`
	Env      map[string]string `json:"env"`
}

type Service struct {
	Name    string   `json:"name"`
	Enabled bool     `json:"enabled"`
	Group   string   `json:"group"`
	Port    int      `json:"port"`
	Route   string   `json:"route"`
	Routes  []string `json:"routes"`  // 额外路径;以 "=" 开头表示精确匹配(如 "=/")
	Bin     string   `json:"bin"`     // apps/<名称>/ 下的可执行文件,默认与项目同名
	Workdir string   `json:"workdir"` // "app" 表示在程序目录运行,默认在 data/<名称>
	// 转发前去掉 route 前缀(项目本身不支持子路径,但网页资源用相对路径时可用)
	StripPrefix bool `json:"stripPrefix"`
	// 环境变量前缀:默认是"项目名大写_"(如 JIMILY_)。nibrun 里设置 JIMILY_DATABASE_URL,
	// 项目收到的是 DATABASE_URL。设为空字符串表示不转换(项目自己用的就是带前缀的名字,如 NTFY_)。
	EnvPrefix *string `json:"envPrefix"`
	// 这些环境变量如果写成了带路径的网址(如 https://域名/app),自动只保留 https://域名
	OriginOnlyEnv []string `json:"originOnlyEnv"`
	// 项目把部分接口写死在根路径(如 /api)时:来源页面在 prefix 下的请求,按 paths 转给本项目
	ViaReferer *struct {
		Prefix string   `json:"prefix"`
		Paths  []string `json:"paths"`
	} `json:"viaReferer"`
	Wake       []string          `json:"wake"`   // 为空表示路由下任何路径都可唤醒
	Ignore     []string          `json:"ignore"` // 长轮询等:不唤醒、不算活动
	RequireEnv map[string]int    `json:"requireEnv"`
	Args       []string          `json:"args"`
	Env        map[string]string `json:"env"`
	Dirs       []string          `json:"dirs"`
	Symlinks   map[string]string `json:"symlinks"`
	Templates  map[string]string `json:"templates"`
	// files:项目目录里的名字 -> 共享目录 files/ 下的子目录(由 File Browser 统一管理)
	Files        map[string]string `json:"files"`
	IgnoreRegex  []string          `json:"ignoreRegex"`  // 同 ignore,按正则匹配
	WakeWithAuth bool              `json:"wakeWithAuth"` // 带认证信息的请求也可唤醒
	PostStart    [][]string        `json:"postStart"`    // 项目就绪后执行的命令(如创建账号)
	Cron         []CronJob         `json:"cron"`         // 可选定时任务;由启动器统一注册
	CronOnly     bool              `json:"cronOnly"`     // 仅执行 Cron,不注册 HTTP 服务

	HostEnv string `json:"hostEnv"` // 存放本项目公开域名的环境变量名,如 NTFY_HOST

	host     string
	group    *Group
	ignoreRe []*regexp.Regexp
	proxy    *httputil.ReverseProxy
	cmd      *exec.Cmd // 以下字段由 mu 保护
	done     chan struct{}
	ready    bool
	crashes  []time.Time
	blocked  time.Time
}

type Group struct {
	name     string
	memoryMB int
	members  []*Service
	active   int
	last     time.Time
	stopping bool
	pending  *attempt
}

type attempt struct {
	done chan struct{}
	err  error
}

var (
	cfg        Config
	root, data string
	mu         sync.Mutex // 保护状态
	opMu       sync.Mutex // 启停操作串行执行
	groups     []*Group
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

// 由模板生成的配置(可能含密码)放这里,每次启动重新生成,不写进持久化目录。
func runDir() string { return env("RUN_DIR", filepath.Join(os.TempDir(), "launcher")) }

func shared() string {
	d := cfg.SharedDir
	if d == "" {
		d = "files"
	}
	return filepath.Join(data, d)
}

// -check:只检查配置和程序文件,不启动任何项目。
func check() []string {
	var errs []string
	ports, routes := map[int]string{}, map[string]string{}
	for _, p := range cfg.Projects {
		if p.Name == "" || strings.ContainsAny(p.Name, "/ .") {
			errs = append(errs, fmt.Sprintf("项目名不合法: %q", p.Name))
			continue
		}
		if !p.Enabled {
			continue
		}
		if p.CronOnly && len(p.Cron) == 0 {
			errs = append(errs, fmt.Sprintf("%s: cronOnly 项目至少需要一个 Cron 任务", p.Name))
		}
		if !p.CronOnly {
			if p.HostEnv == "" {
				errs = append(errs, fmt.Sprintf("%s:缺少 hostEnv", p.Name))
			}
			g := p.Group
			if g == "" {
				g = p.Name
			}
			if cfg.Groups[g].MemoryMB <= 0 {
				errs = append(errs, fmt.Sprintf("%s:请在 groups 里登记 %q 的 memoryMB", p.Name, g))
			}
			if p.Port < 1024 || p.Port > 65535 {
				errs = append(errs, fmt.Sprintf("%s:端口 %d 不合法", p.Name, p.Port))
			}
			if o, dup := ports[p.Port]; dup {
				errs = append(errs, fmt.Sprintf("%s 与 %s 端口重复: %d", p.Name, o, p.Port))
			}
			ports[p.Port] = p.Name
			for _, r := range append([]string{p.Route}, p.Routes...) {
				_, pat := splitRoute(r)
				if !strings.HasPrefix(strings.TrimLeft(pat, "=~"), "/") {
					errs = append(errs, fmt.Sprintf("%s:路径 %q 必须以 /、=/ 或 ~/ 开头", p.Name, r))
				}
				if o, dup := routes[r]; dup {
					errs = append(errs, fmt.Sprintf("%s 与 %s 路径重复: %s", p.Name, o, r))
				}
				routes[r] = p.Name
			}
			if st, err := os.Stat(p.binPath()); err != nil || st.Mode()&0o111 == 0 {
				errs = append(errs, fmt.Sprintf("%s:找不到可执行文件 %s", p.Name, p.binPath()))
			}
			for _, expr := range p.IgnoreRegex {
				if _, err := regexp.Compile(expr); err != nil {
					errs = append(errs, fmt.Sprintf("%s:正则错误 %q", p.Name, expr))
				}
			}
			for src := range p.Templates {
				if _, err := template.New(src).Funcs(template.FuncMap{"env": os.Getenv, "q": func(string) string { return "" }}).ParseFiles(filepath.Join(root, "config", src)); err != nil {
					errs = append(errs, fmt.Sprintf("%s:模板 %s 有错误: %v", p.Name, src, err))
				}
			}
		}
		for i, job := range p.Cron {
			if err := validateCronSchedule(job.Schedule); err != nil {
				errs = append(errs, fmt.Sprintf("%s:cron[%d]: %v", p.Name, i, err))
				continue
			}
			bin := cronBinPath(p, job)
			if st, err := os.Stat(bin); err != nil || st.Mode()&0o111 == 0 {
				errs = append(errs, fmt.Sprintf("%s:cron[%d] 找不到可执行文件 %s", p.Name, i, bin))
			}
		}
	}
	return errs
}

func expand(v string) string {
	return os.Expand(v, func(k string) string {
		switch k {
		case "DATA":
			return data
		case "RUN":
			return runDir()
		}
		return os.Getenv(k)
	})
}

func (s *Service) envPrefix() string {
	if s.EnvPrefix != nil {
		return *s.EnvPrefix
	}
	return strings.ToUpper(strings.ReplaceAll(s.Name, "-", "_")) + "_"
}

func (s *Service) environ() []string {
	// 网关密钥只给启动器用,不传给子项目
	var e []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PROXY_KEY=") {
			e = append(e, kv)
		}
	}
	// 项目独有的变量:JIMILY_DATABASE_URL -> DATABASE_URL(放在 projects.json 的 env 之前,启动器自己的设置优先)
	if p := s.envPrefix(); p != "" {
		for _, kv := range os.Environ() {
			if i := strings.IndexByte(kv, '='); i > len(p) && strings.HasPrefix(kv, p) {
				e = append(e, kv[len(p):])
			}
		}
	}
	for k, v := range s.Env {
		e = append(e, k+"="+expand(v))
	}
	for _, k := range s.OriginOnlyEnv {
		v := os.Getenv(k)
		if sv, ok := s.Env[k]; ok {
			v = expand(sv)
		}
		if u, err := url.Parse(strings.TrimSpace(v)); err == nil && u.Scheme != "" && u.Host != "" {
			e = append(e, k+"="+u.Scheme+"://"+u.Host)
		}
	}
	return e
}

func seconds(n int) time.Duration { return time.Duration(n) * time.Second }

// ---- 备份期间的暂停状态 ----
var (
	paused      bool // 以下由 mu 保护
	pausedUntil time.Time
)

func isPaused() bool {
	mu.Lock()
	defer mu.Unlock()
	if paused && time.Now().After(pausedUntil) {
		paused = false // 超时自动恢复,防止备份进程崩溃后一直停着
	}
	return paused
}

// 小型虚拟机上取整机用量;在大宿主机的容器里改为累加本容器进程的 RSS。
func usedMB() int {
	var total, avail int
	b, _ := os.ReadFile("/proc/meminfo")
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		v, _ := strconv.Atoi(f[1])
		switch f[0] {
		case "MemTotal:":
			total = v
		case "MemAvailable:":
			avail = v
		}
	}
	if total > 0 && total <= 1024*1024 {
		return (total - avail) / 1024
	}
	pages := 0
	files, _ := filepath.Glob("/proc/[0-9]*/statm")
	for _, p := range files {
		s, err := os.ReadFile(p)
		if f := strings.Fields(string(s)); err == nil && len(f) > 1 {
			n, _ := strconv.Atoi(f[1])
			pages += n
		}
	}
	return pages * os.Getpagesize() / 1024 / 1024
}

// 调用时需持有 mu。
func (g *Group) alive() bool {
	for _, s := range g.members {
		if s.cmd != nil {
			return true
		}
	}
	return false
}

// 找出最久没访问且不忙的组,并标记为正在停止。
func pickVictim(except *Group) *Group {
	mu.Lock()
	defer mu.Unlock()
	var v *Group
	for _, g := range groups {
		if g != except && g.alive() && g.active == 0 && (v == nil || g.last.Before(v.last)) {
			v = g
		}
	}
	if v != nil {
		v.stopping = true
	}
	return v
}

// 调用时需持有 opMu,且 g.stopping 已为 true。
func stopGroup(g *Group, why string) {
	mu.Lock()
	var cmds []*exec.Cmd
	var dones []chan struct{}
	for _, s := range g.members {
		if s.cmd != nil {
			cmds, dones = append(cmds, s.cmd), append(dones, s.done)
		}
	}
	mu.Unlock()
	log.Printf("停止 %s(%s)", g.name, why)
	for _, c := range cmds {
		syscall.Kill(-c.Process.Pid, syscall.SIGTERM)
	}
	deadline := time.After(seconds(cfg.Limits.StopGraceSeconds))
	for i, d := range dones {
		select {
		case <-d:
		case <-deadline:
			for _, c := range cmds[i:] {
				syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
			}
			<-d
		}
	}
	mu.Lock()
	g.stopping = false
	mu.Unlock()
}

func makeRoom(g *Group, canEvict bool) error {
	for {
		used := usedMB()
		if used+g.memoryMB <= cfg.Limits.TotalMB {
			return nil
		}
		mu.Lock()
		others, busy := 0, 0
		for _, o := range groups {
			if o != g && o.alive() {
				others++
				if o.active > 0 {
					busy++
				}
			}
		}
		mu.Unlock()
		info := fmt.Sprintf("已用 %d MB + 需要 %d MB > 上限 %d MB", used, g.memoryMB, cfg.Limits.TotalMB)
		switch {
		case others == 0 && cfg.Limits.AllowSingleOverLimit:
			log.Printf("警告:%s,没有别的项目可停,仍然启动 %s", info, g.name)
			return nil
		case others == 0:
			return fmt.Errorf("内存不足:%s", info)
		case busy == others:
			return fmt.Errorf("其他项目正在使用中,请稍后再试")
		case !canEvict:
			return fmt.Errorf("内存不足,请刷新页面后再操作")
		}
		if v := pickVictim(g); v != nil {
			stopGroup(v, "给 "+g.name+" 腾内存")
		}
	}
}

func prepare(s *Service) error {
	for k, n := range s.RequireEnv {
		if len(os.Getenv(k)) < n {
			return fmt.Errorf("请设置环境变量 %s(至少 %d 位)", k, n)
		}
	}
	dir := filepath.Join(data, s.Name)
	for _, d := range append([]string{"."}, s.Dirs...) {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			return err
		}
	}
	for name, sub := range s.Files {
		if err := os.MkdirAll(filepath.Join(shared(), sub), 0o755); err != nil {
			return err
		}
		link := filepath.Join(dir, name)
		if _, err := os.Lstat(link); os.IsNotExist(err) {
			rel, _ := filepath.Rel(dir, filepath.Join(shared(), sub))
			if err := os.Symlink(rel, link); err != nil {
				return err
			}
		}
	}
	for name, target := range s.Symlinks {
		link := filepath.Join(dir, name)
		if _, err := os.Lstat(link); os.IsNotExist(err) {
			if err := os.Symlink(target, link); err != nil {
				return err
			}
		}
	}
	funcs := template.FuncMap{"env": os.Getenv,
		"q": func(v string) string { b, _ := json.Marshal(v); return string(b) }}
	for src, dst := range s.Templates {
		t, err := template.New(src).Funcs(funcs).ParseFiles(filepath.Join(root, "config", src))
		if err != nil {
			return err
		}
		var out bytes.Buffer
		if err := t.Execute(&out, map[string]string{"Data": data, "Shared": shared()}); err != nil {
			return err
		}
		out2 := filepath.Join(runDir(), s.Name, dst)
		if err := os.MkdirAll(filepath.Dir(out2), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(out2, out.Bytes(), 0o600); err != nil {
			return err
		}
	}
	return nil
}

func spawn(s *Service) (bool, error) {
	mu.Lock()
	running, blocked := s.cmd != nil, time.Now().Before(s.blocked)
	mu.Unlock()
	if running || blocked {
		return false, nil
	}
	if err := prepare(s); err != nil {
		return false, err
	}
	var args []string
	for _, a := range s.Args {
		args = append(args, expand(a))
	}
	c := exec.Command(s.binPath(), args...)
	c.Dir = s.workDir()
	c.Env = s.environ()
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	log.Printf("启动 %s", s.Name)
	if err := c.Start(); err != nil {
		return false, err
	}
	// 内存耗尽时让系统优先结束子项目,保住启动器。
	os.WriteFile(fmt.Sprintf("/proc/%d/oom_score_adj", c.Process.Pid), []byte("500"), 0o644)
	done := make(chan struct{})
	mu.Lock()
	s.cmd, s.done, s.ready = c, done, false
	mu.Unlock()
	go func() {
		err := c.Wait()
		mu.Lock()
		defer mu.Unlock()
		s.cmd, s.ready = nil, false
		if !s.group.stopping {
			now := time.Now()
			recent := []time.Time{now}
			for _, t := range s.crashes {
				if now.Sub(t) < seconds(cfg.Limits.CrashWindowSeconds) {
					recent = append(recent, t)
				}
			}
			s.crashes = recent
			log.Printf("%s 异常退出: %v", s.Name, err)
			if len(recent) >= cfg.Limits.CrashLimit {
				s.blocked = now.Add(seconds(cfg.Limits.CrashCooldownSeconds))
				s.crashes = nil
				log.Printf("%s 连续崩溃,暂停重试", s.Name)
			}
		}
		close(done)
	}()
	return true, nil
}

func postStart(s *Service) {
	for _, argv := range s.PostStart {
		var args []string
		for _, a := range argv {
			args = append(args, expand(a))
		}
		c := exec.Command(s.binPath(), args...)
		c.Dir, c.Env = s.workDir(), s.environ()
		if out, err := c.CombinedOutput(); err != nil {
			log.Printf("%s 初始化命令失败: %v %s", s.Name, err, strings.TrimSpace(string(out)))
		}
	}
}

func waitReady(s *Service) error {
	mu.Lock()
	c, done, ready := s.cmd, s.done, s.ready
	mu.Unlock()
	if c == nil || ready {
		return nil
	}
	end := time.Now().Add(seconds(cfg.Limits.StartTimeoutSeconds))
	for time.Now().Before(end) {
		select {
		case <-done:
			return fmt.Errorf("%s 启动失败,请看日志", s.Name)
		default:
		}
		if conn, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(s.Port), time.Second); err == nil {
			conn.Close()
			mu.Lock()
			s.ready = s.cmd == c
			mu.Unlock()
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
	return fmt.Errorf("%s 启动超时", s.Name)
}

func startGroup(g *Group, canEvict bool) error {
	opMu.Lock()
	defer opMu.Unlock()
	if isPaused() {
		return fmt.Errorf("正在备份数据,请稍后再试")
	}
	mu.Lock()
	alive := g.alive()
	g.last = time.Now()
	mu.Unlock()
	if !alive {
		if err := makeRoom(g, canEvict); err != nil {
			return err
		}
	}
	// 某个成员失败不影响组里其他成员。
	var first error
	for _, s := range g.members {
		started, err := spawn(s)
		if err == nil {
			err = waitReady(s)
		}
		if err == nil && started {
			postStart(s)
		}
		if err != nil {
			log.Print(err)
			if first == nil {
				first = err
			}
		}
	}
	mu.Lock()
	g.last = time.Now()
	mu.Unlock()
	return first
}

func ensure(g *Group, canEvict bool) *attempt {
	mu.Lock()
	defer mu.Unlock()
	if g.pending != nil {
		return g.pending
	}
	a := &attempt{done: make(chan struct{})}
	g.pending = a
	go func() {
		a.err = startGroup(g, canEvict)
		mu.Lock()
		g.pending = nil
		mu.Unlock()
		close(a.done)
	}()
	return a
}

func under(path, prefix string) bool {
	if prefix == "/" {
		return path == "/"
	}
	base := strings.TrimSuffix(prefix, "/")
	return path == base || strings.HasPrefix(path, base+"/")
}

func routeMatch(route, path string) bool {
	if strings.HasPrefix(route, "=") {
		return path == route[1:]
	}
	if strings.HasPrefix(route, "~") {
		return strings.HasPrefix(path, route[1:])
	}
	if route == "/" {
		return true
	}
	base := strings.TrimSuffix(route, "/")
	return path == base || strings.HasPrefix(path, base+"/")
}

type entry struct {
	route   string   // 路径写法,不含方法部分
	methods []string // 为空表示不限方法
	svc     *Service
}

// 路径可写成 "@POST,PUT:=/":只有这些方法的请求才匹配。
func splitRoute(raw string) ([]string, string) {
	if strings.HasPrefix(raw, "@") {
		if i := strings.Index(raw, ":"); i > 0 {
			return strings.Split(raw[1:i], ","), raw[i+1:]
		}
	}
	return nil, raw
}

func (e entry) methodOK(m string) bool {
	if len(e.methods) == 0 {
		return true
	}
	for _, x := range e.methods {
		if strings.EqualFold(x, m) {
			return true
		}
	}
	return false
}

// 精确匹配最优先,其次路径越长越优先,"/" 兜底。
func buildEntries(services []*Service) []entry {
	var es []entry
	for _, s := range services {
		for _, r := range append([]string{s.Route}, s.Routes...) {
			if r != "" {
				m, pat := splitRoute(r)
				es = append(es, entry{pat, m, s})
			}
		}
	}
	sort.SliceStable(es, func(i, j int) bool {
		// 限定了方法的条目最优先,其次精确匹配,其次路径越长越优先
		if ci, cj := len(es[i].methods) > 0, len(es[j].methods) > 0; ci != cj {
			return ci
		}
		ei, ej := strings.HasPrefix(es[i].route, "="), strings.HasPrefix(es[j].route, "=")
		if ei != ej {
			return ei
		}
		return len(es[i].route) > len(es[j].route)
	})
	return es
}

func (s *Service) workDir() string {
	if s.Workdir == "app" {
		return filepath.Join(root, "apps", s.Name)
	}
	return filepath.Join(data, s.Name)
}

func (s *Service) binPath() string {
	b := s.Bin
	if b == "" {
		b = s.Name
	}
	if filepath.IsAbs(b) {
		return b
	}
	return filepath.Join(root, "apps", s.Name, b)
}

func match(list []string, path string) bool {
	for _, p := range list {
		if under(path, p) {
			return true
		}
	}
	return false
}

func refererPath(r *http.Request) string {
	ref := r.Header.Get("Referer")
	if ref == "" {
		return ""
	}
	u, err := url.Parse(ref)
	if err != nil {
		return ""
	}
	return u.Path
}

func page(w http.ResponseWriter, msg string, refresh int) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Retry-After", strconv.Itoa(refresh))
	w.WriteHeader(http.StatusServiceUnavailable)
	fmt.Fprintf(w, `<meta http-equiv="refresh" content="%d"><meta name="viewport" content="width=device-width"><p>%s</p>`, refresh, html.EscapeString(msg))
}

const killSW = `// 由启动器提供:注销旧的 Service Worker,避免它接管整个站点
self.addEventListener('install', () => self.skipWaiting());
self.addEventListener('activate', (event) => {
  event.waitUntil((async () => {
    const keys = await caches.keys();
    await Promise.all(keys.map((k) => caches.delete(k)));
    await self.registration.unregister();
    const clients = await self.clients.matchAll({ type: 'window' });
    clients.forEach((c) => c.navigate(c.url));
  })());
});
`

// 只有带正确密钥的请求才信任 Worker 传来的域名。
func fromWorker(r *http.Request) bool {
	key := os.Getenv("PROXY_KEY")
	return key != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Proxy-Key")), []byte(key)) == 1
}

func serve(services []*Service) http.HandlerFunc {
	byHost := map[string]*Service{}
	for _, s := range services {
		byHost[s.host] = s
	}
	return func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if !fromWorker(r) {
			// 直接访问平台链接:只提供快捷跳转和旧 Service Worker 清理
			if match(cfg.KillServiceWorkers, path) {
				w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
				w.Header().Set("Cache-Control", "no-store")
				w.Write([]byte(killSW))
				return
			}
			for _, s := range services {
				if s.Route != "" && under(path, s.Route) {
					http.Redirect(w, r, "https://"+s.host+"/", http.StatusFound)
					return
				}
			}
			http.NotFound(w, r)
			return
		}
		host := strings.ToLower(r.Header.Get("X-Public-Host"))
		if path == "/__gw/ping" { // 链路自检,不启动任何项目
			w.Header().Set("Cache-Control", "no-store")
			fmt.Fprintf(w, "ok host=%q known=%v\n", host, byHost[host] != nil)
			return
		}
		s := byHost[host]
		if s == nil {
			http.NotFound(w, r)
			return
		}
		if isPaused() {
			page(w, "正在备份数据,请稍后再试", 60)
			return
		}
		// 图标、爬虫之类的请求从不唤醒项目。
		quiet := path == "/favicon.ico" || path == "/robots.txt" || strings.HasPrefix(path, "/.well-known/") || strings.HasPrefix(path, "/apple-touch-icon")
		g := s.group
		quiet = quiet || match(s.Ignore, path)
		// 订阅长连接不唤醒、不算活动;但带 poll=1 的是一次性查询(手机下拉刷新),要正常唤醒。
		if q := r.URL.Query().Get("poll"); q != "1" && q != "true" {
			for _, re := range s.ignoreRe {
				if r.Method == http.MethodGet && re.MatchString(path) {
					quiet = true
				}
			}
		}
		mode := r.Header.Get("Sec-Fetch-Mode")
		navigate := mode == "navigate" || (mode == "" && r.Method == "GET" && strings.Contains(r.Header.Get("Accept"), "text/html"))
		canEvict := navigate || mode == "" // 打开页面或客户端请求;网页后台请求不行
		for tries := 0; ; tries++ {
			mu.Lock()
			if s.ready && !g.stopping {
				if !quiet {
					g.active++
					g.last = time.Now()
				}
				mu.Unlock()
				if !quiet {
					defer func() {
						mu.Lock()
						g.active--
						g.last = time.Now()
						mu.Unlock()
					}()
				}
				s.proxy.ServeHTTP(w, r)
				return
			}
			blocked := time.Now().Before(s.blocked)
			mu.Unlock()
			if blocked {
				page(w, s.Name+" 连续崩溃,几分钟后再试", 60)
				return
			}
			authed := s.WakeWithAuth && (r.Header.Get("Authorization") != "" || r.URL.Query().Get("auth") != "")
			if quiet || (len(s.Wake) > 0 && !match(s.Wake, path) && !authed) {
				http.Error(w, "not running", http.StatusServiceUnavailable)
				return
			}
			if tries > 1 {
				page(w, s.Name+" 暂时无法启动", 10)
				return
			}
			a := ensure(g, canEvict)
			wait := seconds(cfg.Limits.StartTimeoutSeconds)
			if navigate {
				wait = time.Second
			}
			select {
			case <-a.done:
				mu.Lock()
				ok := s.ready
				mu.Unlock()
				if a.err != nil && !ok {
					page(w, a.err.Error(), 10)
					return
				}
			case <-time.After(wait):
				page(w, s.Name+" 启动中…", 2)
				return
			case <-r.Context().Done():
				return
			}
		}
	}
}

// 闲置停止,以及运行中的内存监控。
func monitor() {
	for range time.Tick(10 * time.Second) {
		opMu.Lock()
		for _, g := range groups {
			mu.Lock()
			idle := g.alive() && g.active == 0 && time.Since(g.last) >= seconds(cfg.Limits.IdleSeconds)
			g.stopping = g.stopping || idle
			mu.Unlock()
			if idle {
				stopGroup(g, "闲置")
			}
		}
		if used := usedMB(); used > cfg.Limits.TotalMB {
			mu.Lock()
			n := 0
			for _, g := range groups {
				if g.alive() {
					n++
				}
			}
			mu.Unlock()
			var v *Group
			if n > 1 {
				v = pickVictim(nil)
			}
			if v != nil {
				stopGroup(v, fmt.Sprintf("内存 %d MB 超限", used))
			} else if n > 0 {
				log.Printf("内存 %d MB 超过 %d MB,当前没有可停的组", used, cfg.Limits.TotalMB)
			}
		}
		opMu.Unlock()
	}
}

// ---- Cron 验证(设置环境变量 CRON_TEST=1 时才启用) ----

func describePath(p string) string {
	linfo, err := os.Lstat(p)
	if err != nil {
		return fmt.Sprintf("不存在(%v)", err)
	}
	mode := linfo.Mode()
	uid := uint32(0)
	gid := uint32(0)
	if st, ok := linfo.Sys().(*syscall.Stat_t); ok {
		uid, gid = st.Uid, st.Gid
	}
	info := fmt.Sprintf("mode=%v(%#o) uid=%d gid=%d", mode, mode.Perm(), uid, gid)
	if mode&os.ModeSymlink != 0 {
		link, _ := os.Readlink(p)
		target, _ := filepath.EvalSymlinks(p)
		info += fmt.Sprintf(" link=%q -> %q", link, target)
		if tinfo, err := os.Stat(p); err == nil {
			tuid, tgid := uint32(0), uint32(0)
			if tst, ok := tinfo.Sys().(*syscall.Stat_t); ok {
				tuid, tgid = tst.Uid, tst.Gid
			}
			info += fmt.Sprintf(" target_mode=%v(%#o) target_uid=%d target_gid=%d", tinfo.Mode(), tinfo.Mode().Perm(), tuid, tgid)
		}
	}
	return info
}

func walkMatch(rootDir, needle string, maxDepth int, limit int) []string {
	var hits []string
	baseDepth := strings.Count(filepath.Clean(rootDir), string(os.PathSeparator))
	_ = filepath.WalkDir(rootDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		depth := strings.Count(filepath.Clean(path), string(os.PathSeparator)) - baseDepth
		if depth > maxDepth {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		name := strings.ToLower(d.Name())
		if strings.Contains(name, needle) {
			hits = append(hits, path)
			if len(hits) >= limit {
				return filepath.SkipAll
			}
		}
		return nil
	})
	return hits
}

const (
	cronBegin = "# BEGIN NIBRUN-STACK MANAGED CRON"
	cronEnd   = "# END NIBRUN-STACK MANAGED CRON"
)

func validateCronSchedule(schedule string) error {
	if strings.ContainsAny(schedule, "\r\n") {
		return fmt.Errorf("schedule 不能包含换行符")
	}
	if len(strings.Fields(schedule)) != 5 {
		return fmt.Errorf("schedule 必须是五段 Cron 表达式")
	}
	return nil
}

func cronBinPath(s *Service, job CronJob) string {
	if job.Bin == "" {
		return s.binPath()
	}
	if filepath.IsAbs(job.Bin) {
		return job.Bin
	}
	return filepath.Join(root, "apps", s.Name, job.Bin)
}

func shellQuote(v string) string {
	return "'" + strings.ReplaceAll(v, "'", "'\"'\"'") + "'"
}

// 只替换启动器自己的区块,保留用户和平台写入的其他 Cron 任务。
func replaceManagedCron(existing, managed string) (string, error) {
	lines := strings.Split(strings.TrimRight(existing, "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		lines = nil
	}
	begin, end := -1, -1
	for i, line := range lines {
		switch line {
		case cronBegin:
			if begin >= 0 || end >= 0 {
				return "", fmt.Errorf("crontab 管理区块标记重复或顺序错误")
			}
			begin = i
		case cronEnd:
			if begin < 0 || end >= 0 {
				return "", fmt.Errorf("crontab 管理区块结束标记异常")
			}
			end = i
		}
	}
	if (begin >= 0) != (end >= 0) || (begin >= 0 && end < begin) {
		return "", fmt.Errorf("crontab 管理区块标记不完整")
	}
	if begin >= 0 {
		lines = append(lines[:begin], lines[end+1:]...)
	}
	base := strings.TrimRight(strings.Join(lines, "\n"), "\n")
	managed = strings.TrimSpace(managed)
	if managed == "" {
		if base == "" {
			return "", nil
		}
		return base + "\n", nil
	}
	block := cronBegin + "\n" + managed + "\n" + cronEnd
	if base == "" {
		return block + "\n", nil
	}
	return base + "\n\n" + block + "\n", nil
}

func readCrontab() (string, error) {
	if _, err := exec.LookPath("crontab"); err != nil {
		return "", fmt.Errorf("找不到 crontab 命令: %w", err)
	}
	out, err := exec.Command("crontab", "-l").CombinedOutput()
	if err == nil {
		return string(out), nil
	}
	if strings.Contains(strings.ToLower(string(out)), "no crontab") {
		return "", nil
	}
	return "", fmt.Errorf("读取 crontab 失败: %w: %s", err, strings.TrimSpace(string(out)))
}

func registerProjectCrons() error {
	var entries []string
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("获取启动器路径失败: %w", err)
	}
	self, err = filepath.Abs(self)
	if err != nil {
		return err
	}
	for _, s := range cfg.Projects {
		if !s.Enabled {
			continue
		}
		for i, job := range s.Cron {
			if err := validateCronSchedule(job.Schedule); err != nil {
				return fmt.Errorf("项目 %s cron[%d]: %w", s.Name, i, err)
			}
			command := strings.Join([]string{
				shellQuote(self), "cron", shellQuote(s.Name), strconv.Itoa(i),
			}, " ")
			entries = append(entries, job.Schedule+" "+command)
		}
	}
	existing, err := readCrontab()
	if err != nil {
		return err
	}
	managed := strings.Join(entries, "\n")
	next, err := replaceManagedCron(existing, managed)
	if err != nil {
		return err
	}
	if next == existing {
		log.Printf("[cron] 任务表没有变化,跳过更新")
		return nil
	}
	if next == "" {
		out, err := exec.Command("crontab", "-r").CombinedOutput()
		if err != nil && !strings.Contains(strings.ToLower(string(out)), "no crontab") {
			return fmt.Errorf("清理启动器 Cron 失败: %w: %s", err, strings.TrimSpace(string(out)))
		}
		log.Printf("[cron] 已移除启动器管理的任务,保留其他任务")
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "crontab", "-")
	cmd.Stdin = strings.NewReader(next)
	out, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("写入 crontab 超时")
	}
	if err != nil {
		return fmt.Errorf("更新 crontab 失败: %w: %s", err, strings.TrimSpace(string(out)))
	}
	log.Printf("[cron] 已注册 %d 个项目定时任务", len(entries))
	return nil
}

func runProjectCron(project string, index int) error {
	var service *Service
	for _, s := range cfg.Projects {
		if s.Name == project && s.Enabled {
			service = s
			break
		}
	}
	if service == nil {
		return fmt.Errorf("找不到启用的项目 %q", project)
	}
	if index < 0 || index >= len(service.Cron) {
		return fmt.Errorf("项目 %s 不存在 cron[%d]", project, index)
	}
	job := service.Cron[index]
	if err := validateCronSchedule(job.Schedule); err != nil {
		return err
	}
	if err := prepare(service); err != nil {
		return fmt.Errorf("准备项目 %s 失败: %w", project, err)
	}
	lockPath := filepath.Join(data, service.Name, fmt.Sprintf(".cron-%d.lock", index))
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if err == syscall.EWOULDBLOCK || err == syscall.EAGAIN {
			log.Printf("[cron] 跳过 %s[%d]: 上一次任务尚未结束", project, index)
			return nil
		}
		return fmt.Errorf("获取任务锁失败: %w", err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)

	bin := cronBinPath(service, job)
	args := make([]string, len(job.Args))
	for i, arg := range job.Args {
		args[i] = expand(arg)
	}
	cmd := exec.Command(bin, args...)
	cmd.Dir = service.workDir()
	cmd.Env = service.environ()
	for k, v := range job.Env {
		cmd.Env = append(cmd.Env, k+"="+expand(v))
	}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	log.Printf("[cron] 开始执行 %s[%d]: %s %s", project, index, bin, strings.Join(args, " "))
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("项目 %s cron[%d] 执行失败: %w", project, index, err)
	}
	log.Printf("[cron] 完成 %s[%d]", project, index)
	return nil
}

// ================= 备份:launcher backup(由 Cron 调用) =================

const defaultRcloneConf = `# rclone 连接配置。这个文件可以在 File Browser 里直接编辑,改完下次备份就生效。
#
# 注意:这里不要写账号和密码!账号密码放在 nibrun 的环境变量里:
#   RCLONE_KOOFR_USER           = 你的 Koofr 邮箱
#   RCLONE_KOOFR_PASSWORD_PLAIN = 你的 Koofr "应用专用密码"(直接写原文,启动器会自动转换成 rclone 需要的格式)
# rclone 会自动把这两个变量补到下面的 [koofr] 里。
#
# 变量名带 _PLAIN 后缀 = 你写的是原文,启动器备份前会自动加密转换。
# 不带后缀的 RCLONE_KOOFR_PASSWORD 则要填 "rclone obscure" 处理过的字符串(两种写法二选一,不要同时设置)。
# 注意:这种"加密"只是 rclone 要求的格式,不是真正的保密,环境变量本身仍要妥善保管。
#
# 想换别的存储,再加一段 [名字] 即可。是否需要 _PLAIN 取决于选项类型:
#   需要加密格式的(密码类):WebDAV 的 RCLONE_WEBDAV_PASS、SFTP 的 RCLONE_SFTP_PASS、FTP/SMB/Mega 的 PASS 等
#       -> 用 RCLONE_WEBDAV_PASS_PLAIN 这样的写法填原文
#   不需要加密格式的:S3 兼容存储的 RCLONE_S3_ACCESS_KEY_ID、RCLONE_S3_SECRET_ACCESS_KEY 等
#       -> 直接写原文,不要加 _PLAIN

[koofr]
type = koofr
provider = koofr
`

const defaultBackupConf = `# 备份任务配置。每行一个设置:名字 = 值;以 # 开头的是注释。
# 这个文件可以在 File Browser 里直接编辑,改完下次备份就生效。
# 写错了不会悄悄跳过:这次备份会失败,并往 ntfy 的 backup 主题发一条通知。
#
# 备份时间不在这里,在 config__projects.json 的 rclone 项目里(UTC 时间,中国时间减 8 小时)。
# 备份一律使用 copy(只新增和更新),绝不会删除远端文件。

# 总开关
enabled = yes

# 备份到哪里:远端名:路径(远端名对应 rclone.conf 里的 [名字])
remote = koofr:nibrun-backup

# 备份哪里(默认整个数据目录)
source = ${DATA}

# 不备份的内容(相对于 source;可以写多行 exclude)
exclude = filebrowser/tmp/**

# 保留历史版本:被新文件覆盖的旧文件,会按日期放进下面的目录
# 这样即使某天备份到了损坏的数据库,之前的好版本还在
keep_history = yes
history_remote = koofr:nibrun-backup-history
history_keep_days = 30

# 备份前先暂停所有项目,保证数据库文件是关闭状态(强烈建议保持 yes)
pause_projects = yes
# 有人正在使用、暂时停不下来时,最多等多少秒
pause_wait_seconds = 120
# 暂停失败时是否照样备份(no = 这次放弃并通知,更安全)
continue_if_pause_fails = no

# 并发和重试
transfers = 2
checkers = 4
retries = 3
# 限速,例如 2M;留空表示不限速
bwlimit =
# 单次备份最长多少分钟,超时会强行结束
max_minutes = 180

# 开始前检查这些环境变量是否已设置(用逗号分隔)。带 _PLAIN 后缀的写法也算已设置
require_env = RCLONE_KOOFR_USER, RCLONE_KOOFR_PASSWORD

# 结果通知(发到你自己的 ntfy 主题)
notify = yes
notify_topic = backup

# 试运行:yes = 只显示会做什么,不真正上传
dry_run = no
`

type backupConf struct {
	Enabled, KeepHistory, PauseProjects, ContinueIfPauseFails, Notify, DryRun bool
	Remote, Source, HistoryRemote, BwLimit, NotifyTopic                       string
	Excludes, RequireEnv                                                      []string
	HistoryKeepDays, Transfers, Checkers, Retries, MaxMinutes, PauseWait      int
}

func rcloneDir() string { return filepath.Join(data, "rclone") }

func rcloneEnabled() bool {
	for _, p := range cfg.Projects {
		if p.Name == "rclone" && p.Enabled {
			return true
		}
	}
	return false
}

// 首次启动时生成带注释的默认文件,已存在的不会覆盖。
func ensureRcloneFiles() error {
	if err := os.MkdirAll(rcloneDir(), 0o755); err != nil {
		return err
	}
	for name, content := range map[string]string{"rclone.conf": defaultRcloneConf, "backup.conf": defaultBackupConf} {
		path := filepath.Join(rcloneDir(), name)
		if _, err := os.Stat(path); os.IsNotExist(err) {
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				return err
			}
			log.Printf("[backup] 已生成默认配置 %s", path)
		}
	}
	return nil
}

func parseBool(v string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "yes", "true", "on", "1":
		return true, nil
	case "no", "false", "off", "0":
		return false, nil
	}
	return false, fmt.Errorf("应填 yes 或 no,实际是 %q", v)
}

func parseIntIn(v string, lo, hi int) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < lo || n > hi {
		return 0, fmt.Errorf("应填 %d 到 %d 之间的整数,实际是 %q", lo, hi, v)
	}
	return n, nil
}

var remoteRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_. -]*:[^\x00]*$`)
var bwRe = regexp.MustCompile(`^[0-9A-Za-z:./,\- ]{1,64}$`)

func parseBackupConf(path string) (*backupConf, error) {
	c := &backupConf{
		Enabled: true, Remote: "koofr:nibrun-backup", Source: "${DATA}",
		KeepHistory: true, HistoryRemote: "koofr:nibrun-backup-history", HistoryKeepDays: 30,
		PauseProjects: true, PauseWait: 120, Transfers: 2, Checkers: 4, Retries: 3, MaxMinutes: 180,
		Notify: true, NotifyTopic: "backup",
		RequireEnv: []string{"RCLONE_KOOFR_USER", "RCLONE_KOOFR_PASSWORD"},
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	for n, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		i := strings.IndexByte(line, '=')
		if i < 0 {
			return nil, fmt.Errorf("backup.conf 第 %d 行缺少 =:%q", n+1, line)
		}
		key, val := strings.ToLower(strings.TrimSpace(line[:i])), strings.Trim(strings.TrimSpace(line[i+1:]), `"'`)
		var e error
		switch key {
		case "enabled":
			c.Enabled, e = parseBool(val)
		case "remote":
			c.Remote = val
		case "source":
			c.Source = val
		case "exclude":
			if val != "" {
				c.Excludes = append(c.Excludes, val)
			}
		case "keep_history":
			c.KeepHistory, e = parseBool(val)
		case "history_remote":
			c.HistoryRemote = val
		case "history_keep_days":
			c.HistoryKeepDays, e = parseIntIn(val, 1, 3650)
		case "pause_projects":
			c.PauseProjects, e = parseBool(val)
		case "pause_wait_seconds":
			c.PauseWait, e = parseIntIn(val, 0, 1800)
		case "continue_if_pause_fails":
			c.ContinueIfPauseFails, e = parseBool(val)
		case "transfers":
			c.Transfers, e = parseIntIn(val, 1, 8)
		case "checkers":
			c.Checkers, e = parseIntIn(val, 1, 16)
		case "retries":
			c.Retries, e = parseIntIn(val, 0, 10)
		case "bwlimit":
			c.BwLimit = val
			if val != "" && !bwRe.MatchString(val) {
				e = fmt.Errorf("限速格式不对:%q", val)
			}
		case "max_minutes":
			c.MaxMinutes, e = parseIntIn(val, 1, 1440)
		case "require_env":
			c.RequireEnv = nil
			for _, k := range strings.Split(val, ",") {
				if k = strings.TrimSpace(k); k != "" {
					c.RequireEnv = append(c.RequireEnv, k)
				}
			}
		case "notify":
			c.Notify, e = parseBool(val)
		case "notify_topic":
			c.NotifyTopic = val
			if !regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`).MatchString(val) {
				e = fmt.Errorf("主题名只能含字母、数字、-、_:%q", val)
			}
		case "dry_run":
			c.DryRun, e = parseBool(val)
		default:
			return nil, fmt.Errorf("backup.conf 第 %d 行有不认识的设置 %q", n+1, key)
		}
		if e != nil {
			return nil, fmt.Errorf("backup.conf 第 %d 行 %s:%v", n+1, key, e)
		}
	}
	if !remoteRe.MatchString(c.Remote) {
		return nil, fmt.Errorf("remote 应写成 远端名:路径,实际是 %q", c.Remote)
	}
	if c.KeepHistory {
		if !remoteRe.MatchString(c.HistoryRemote) {
			return nil, fmt.Errorf("history_remote 应写成 远端名:路径,实际是 %q", c.HistoryRemote)
		}
		if strings.SplitN(c.HistoryRemote, ":", 2)[0] != strings.SplitN(c.Remote, ":", 2)[0] {
			return nil, fmt.Errorf("history_remote 必须和 remote 使用同一个远端(冒号前的名字要相同)")
		}
		if c.HistoryRemote == c.Remote {
			return nil, fmt.Errorf("history_remote 不能和 remote 相同")
		}
	}
	return c, nil
}

func publicPort() string { return env("PORT", env("LISTEN_PORT", cfg.ListenDefault)) }

// 发一条结果通知到自己的 ntfy;失败只记日志。必须在恢复项目之后调用。
func notifyBackup(c *backupConf, ok bool, text string) {
	topic := "backup"
	if c != nil {
		if !c.Notify {
			return
		}
		topic = c.NotifyTopic
	}
	title, prio, tags := "nibrun backup OK", "default", "white_check_mark"
	if !ok {
		title, prio, tags = "nibrun backup FAILED", "high", "warning"
	}
	req, err := http.NewRequest("POST", fmt.Sprintf("http://127.0.0.1:%s/%s", publicPort(), topic), strings.NewReader(text))
	if err != nil {
		return
	}
	req.SetBasicAuth(os.Getenv("ADMIN_USERNAME"), os.Getenv("ADMIN_PASSWORD"))
	// 走和 Worker 相同的入口,按域名交给 ntfy
	req.Header.Set("X-Proxy-Key", os.Getenv("PROXY_KEY"))
	req.Header.Set("X-Public-Host", strings.ToLower(os.Getenv("NTFY_HOST")))
	req.Header.Set("Title", title)
	req.Header.Set("Priority", prio)
	req.Header.Set("Tags", tags)
	resp, err := (&http.Client{Timeout: 40 * time.Second}).Do(req)
	if err != nil {
		log.Printf("[backup] 发送通知失败: %v", err)
		return
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		log.Printf("[backup] 通知返回 %d(检查 ADMIN_USERNAME/ADMIN_PASSWORD 和主题名)", resp.StatusCode)
	}
}

var plainEnvRe = regexp.MustCompile(`^RCLONE_[A-Z0-9_]+_PLAIN$`)

// 把 RCLONE_xxx_PLAIN(原文)转换成 RCLONE_xxx(rclone 要求的加密格式)。
// 原文通过标准输入交给 rclone obscure,不出现在命令行里;日志里只写变量名,不写值。
func rcloneEnviron(rclone string) ([]string, error) {
	base := os.Environ()
	var out, converted []string
	for _, kv := range base {
		i := strings.IndexByte(kv, '=')
		if i <= 0 || !plainEnvRe.MatchString(kv[:i]) {
			out = append(out, kv)
			continue
		}
		name, val := kv[:i], kv[i+1:]
		target := strings.TrimSuffix(name, "_PLAIN")
		if val == "" {
			continue
		}
		if os.Getenv(target) != "" {
			return nil, fmt.Errorf("同时设置了 %s 和 %s,请只保留其中一个", target, name)
		}
		cmd := exec.Command(rclone, "obscure", "-")
		cmd.Stdin = strings.NewReader(val)
		b, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("转换 %s 失败: %v", name, err)
		}
		out = append(out, target+"="+strings.TrimSpace(string(b)))
		converted = append(converted, name)
	}
	if len(converted) > 0 {
		log.Printf("[backup] 已把 %s 转换为 rclone 需要的加密格式", strings.Join(converted, ", "))
	}
	return out, nil
}

func rcloneArgs(c *backupConf, src string) []string {
	args := []string{"copy", src, c.Remote,
		"--transfers", strconv.Itoa(c.Transfers), "--checkers", strconv.Itoa(c.Checkers),
		"--retries", strconv.Itoa(c.Retries), "--low-level-retries", "10",
		"--log-level", "NOTICE", "--stats", "5m", "--stats-log-level", "NOTICE", "--stats-one-line",
		"--skip-links", "--exclude=rclone/.cron-*.lock",
		// 日志在备份过程中还在写入,不上传
		"--exclude=rclone/backup.log*"}
	for _, ex := range c.Excludes {
		args = append(args, "--exclude="+ex)
	}
	if c.KeepHistory {
		args = append(args, "--backup-dir="+strings.TrimRight(c.HistoryRemote, "/")+"/"+time.Now().UTC().Format("2006-01-02"))
	}
	if c.BwLimit != "" {
		args = append(args, "--bwlimit", c.BwLimit)
	}
	if c.DryRun {
		args = append(args, "--dry-run")
	}
	return args
}

// 清理超过保留天数的历史版本。历史目录还不存在时直接跳过;失败只记日志,不影响本次备份。
func pruneHistory(rclone string, c *backupConf, envv []string) {
	run := func(quiet bool, args ...string) error {
		cmd := exec.Command(rclone, args...)
		cmd.Env = envv
		if !quiet {
			cmd.Stdout, cmd.Stderr = backupOut, backupOut
		}
		return cmd.Run()
	}
	if err := run(true, "lsf", c.HistoryRemote, "--max-depth", "1", "--retries", "1"); err != nil {
		return // 目录不存在(还没有历史版本)或暂时无法访问
	}
	if err := run(false, "delete", c.HistoryRemote, "--min-age", fmt.Sprintf("%dd", c.HistoryKeepDays), "--log-level", "NOTICE"); err != nil {
		log.Printf("[backup] 清理过期历史版本失败(不影响本次备份): %v", err)
		return
	}
	if err := run(false, "rmdirs", c.HistoryRemote, "--leave-root", "--log-level", "NOTICE"); err != nil {
		log.Printf("[backup] 清理空目录失败(不影响本次备份): %v", err)
	}
}

// 备份期间 rclone 的输出目的地;打开日志文件后同时写入 backup.log。
var backupOut io.Writer = os.Stdout

const backupLogMax = 1 << 20 // 超过 1 MB 轮换一次,只保留当前和上一份

// 让启动器日志和 rclone 输出同时写到 rclone/backup.log。打不开文件时照常备份。
func openBackupLog() (closeLog func()) {
	path := filepath.Join(rcloneDir(), "backup.log")
	if st, err := os.Stat(path); err == nil && st.Size() > backupLogMax {
		if err := os.Rename(path, path+".1"); err != nil {
			log.Printf("[backup] 轮换日志失败: %v", err)
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		log.Printf("[backup] 无法写入日志文件: %v", err)
		return func() {}
	}
	previous := log.Writer()
	log.SetOutput(io.MultiWriter(previous, f))
	backupOut = io.MultiWriter(os.Stdout, f)
	return func() {
		log.SetOutput(previous)
		backupOut = os.Stdout
		f.Close()
	}
}

func runBackup(cliDryRun bool) error {
	started := time.Now()
	if err := ensureRcloneFiles(); err != nil {
		return err
	}
	defer openBackupLog()()
	c, err := parseBackupConf(filepath.Join(rcloneDir(), "backup.conf"))
	if err != nil {
		log.Printf("[backup] 配置有误: %v", err)
		notifyBackup(nil, false, "备份配置有误,这次没有备份:"+err.Error())
		return err
	}
	if !c.Enabled {
		log.Printf("[backup] backup.conf 里 enabled = no,跳过")
		return nil
	}
	if cliDryRun {
		c.DryRun = true
	}
	fail := func(msg string) error {
		log.Printf("[backup] %s", msg)
		notifyBackup(c, false, msg)
		return fmt.Errorf("%s", msg)
	}
	for _, k := range c.RequireEnv {
		if os.Getenv(k) == "" && os.Getenv(k+"_PLAIN") == "" {
			return fail("缺少环境变量 " + k + "(或 " + k + "_PLAIN),请在 nibrun 里添加后重新部署")
		}
	}
	rclone := filepath.Join(root, "apps", "rclone", "rclone")
	renv, err := rcloneEnviron(rclone)
	if err != nil {
		return fail(err.Error())
	}
	src := filepath.Clean(expand(c.Source))
	if st, err := os.Stat(src); err != nil || !st.IsDir() {
		return fail("source 不是有效的目录:" + src)
	}

	pausedByUs := false
	if c.PauseProjects && !c.DryRun {
		log.Printf("[backup] 暂停所有项目(最多等 %d 秒)", c.PauseWait)
		if err := controlPause(time.Duration(c.MaxMinutes+30)*time.Minute, time.Duration(c.PauseWait)*time.Second); err != nil {
			if !c.ContinueIfPauseFails {
				return fail("无法暂停项目,这次放弃备份:" + err.Error())
			}
			log.Printf("[backup] 警告:无法暂停项目(%v),按设置继续备份", err)
		} else {
			pausedByUs = true
		}
	}
	resume := func() {
		if pausedByUs {
			pausedByUs = false
			if err := controlResume(); err != nil {
				log.Printf("[backup] 恢复项目失败(超时后会自动恢复): %v", err)
			}
		}
	}
	defer resume()

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(c.MaxMinutes)*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, rclone, rcloneArgs(c, src)...)
	cmd.Env = renv
	if os.Getenv("RCLONE_CONFIG") == "" {
		cmd.Env = append(cmd.Env, "RCLONE_CONFIG="+filepath.Join(rcloneDir(), "rclone.conf"))
	}
	cmd.Env = append(cmd.Env, "GOGC=50")
	cmd.Stdout, cmd.Stderr = backupOut, backupOut
	log.Printf("[backup] 开始:%s -> %s(历史版本=%v 试运行=%v)", src, c.Remote, c.KeepHistory, c.DryRun)
	runErr := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		runErr = fmt.Errorf("超过 %d 分钟,已强行结束", c.MaxMinutes)
	}
	if runErr == nil && c.KeepHistory && !c.DryRun {
		pruneHistory(rclone, c, cmd.Env)
	}
	resume() // 先恢复项目,再发通知(暂停期间通知也会被挡住)
	dur := time.Since(started).Round(time.Second)
	if runErr != nil {
		return fail(fmt.Sprintf("备份失败(用时 %s):%v", dur, runErr))
	}
	msg := fmt.Sprintf("备份完成,用时 %s,目标 %s", dur, c.Remote)
	if c.DryRun {
		msg = "试运行完成(没有真正上传),用时 " + dur.String()
	}
	log.Printf("[backup] %s", msg)
	notifyBackup(c, true, msg)
	return nil
}

// ================= 本机控制入口:暂停 / 恢复 =================

func controlPort() int {
	if cfg.ControlPort > 0 {
		return cfg.ControlPort
	}
	return 14500
}

// 暂停:先拒绝新请求,再等正在使用的请求结束,然后停掉所有项目。
func pauseAll(ttl, wait time.Duration) error {
	mu.Lock()
	paused, pausedUntil = true, time.Now().Add(ttl)
	mu.Unlock()
	deadline := time.Now().Add(wait)
	for {
		busy := false
		opMu.Lock()
		for _, g := range groups {
			mu.Lock()
			alive, idle := g.alive(), g.active == 0
			if alive && idle {
				g.stopping = true
			}
			mu.Unlock()
			switch {
			case alive && idle:
				stopGroup(g, "备份暂停")
			case alive:
				busy = true
			}
		}
		opMu.Unlock()
		if !busy {
			return nil
		}
		if time.Now().After(deadline) {
			mu.Lock()
			paused = false
			mu.Unlock()
			return fmt.Errorf("仍有项目正在被使用")
		}
		time.Sleep(2 * time.Second)
	}
}

func startControl() {
	mux := http.NewServeMux()
	mux.HandleFunc("/pause", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "需要 POST", http.StatusMethodNotAllowed)
			return
		}
		ttl, _ := strconv.Atoi(r.URL.Query().Get("ttl"))
		wait, _ := strconv.Atoi(r.URL.Query().Get("wait"))
		if ttl <= 0 || ttl > 25*3600 {
			ttl = 3 * 3600
		}
		if wait < 0 || wait > 1800 {
			wait = 120
		}
		if err := pauseAll(seconds(ttl), seconds(wait)); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		fmt.Fprintln(w, "paused")
	})
	mux.HandleFunc("/resume", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paused = false
		mu.Unlock()
		fmt.Fprintln(w, "resumed")
	})
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "{\"paused\":%v}\n", isPaused())
	})
	srv := &http.Server{Addr: fmt.Sprintf("127.0.0.1:%d", controlPort()), Handler: mux}
	go func() {
		if err := srv.ListenAndServe(); err != nil {
			log.Printf("[control] 控制入口启动失败: %v", err)
		}
	}()
}

func controlCall(path string, timeout time.Duration) error {
	req, _ := http.NewRequest("POST", fmt.Sprintf("http://127.0.0.1:%d%s", controlPort(), path), nil)
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return fmt.Errorf("连接控制入口失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("%d %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

func controlPause(ttl, wait time.Duration) error {
	return controlCall(fmt.Sprintf("/pause?ttl=%d&wait=%d", int(ttl.Seconds()), int(wait.Seconds())), wait+time.Minute)
}

func controlResume() error { return controlCall("/resume", 15*time.Second) }

func main() {
	root = env("APP_ROOT", "/app")
	data = env("DATA_DIR", filepath.Join(root, "data"))
	raw, err := os.ReadFile(filepath.Join(root, "config", "projects.json"))
	must(err)
	must(json.Unmarshal(raw, &cfg))
	if len(os.Args) > 1 && os.Args[1] == "-check" {
		if errs := check(); len(errs) > 0 {
			for _, e := range errs {
				fmt.Fprintln(os.Stderr, "配置错误:", e)
			}
			os.Exit(1)
		}
		fmt.Println("配置检查通过")
		return
	}
	for k, v := range cfg.Defaults {
		if os.Getenv(k) == "" {
			os.Setenv(k, v)
		}
	}
	if rcloneEnabled() {
		if err := ensureRcloneFiles(); err != nil {
			log.Printf("[backup] 生成 rclone 默认配置失败: %v", err)
		}
	}
	if len(os.Args) >= 2 && os.Args[1] == "backup" {
		if err := runBackup(len(os.Args) > 2 && os.Args[2] == "--dry-run"); err != nil {
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 4 && os.Args[1] == "cron" {
		index, err := strconv.Atoi(os.Args[3])
		must(err)
		if err := runProjectCron(os.Args[2], index); err != nil {
			log.Fatal(err)
		}
		return
	}

	byName := map[string]*Group{}
	var services []*Service
	for _, s := range cfg.Projects {
		if !s.Enabled || s.CronOnly {
			continue
		}
		name := s.Group
		if name == "" {
			name = s.Name
		}
		g := byName[name]
		if g == nil {
			g = &Group{name: name, memoryMB: cfg.Groups[name].MemoryMB}
			if g.memoryMB == 0 {
				log.Fatalf("请在 groups 里给 %s 登记 memoryMB", name)
			}
			byName[name] = g
			groups = append(groups, g)
		}
		for _, expr := range s.IgnoreRegex {
			s.ignoreRe = append(s.ignoreRe, regexp.MustCompile(expr))
		}
		s.group = g
		g.members = append(g.members, s)
		s.proxy = httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: "127.0.0.1:" + strconv.Itoa(s.Port)})
		s.proxy.FlushInterval = -1
		s.host = strings.ToLower(strings.TrimSpace(os.Getenv(s.HostEnv)))
		if s.host == "" || strings.ContainsAny(s.host, "/: ") {
			log.Fatalf("请设置环境变量 %s,只填域名,如 app.example.com", s.HostEnv)
		}
		for _, o := range services {
			if o.host == s.host {
				log.Fatalf("%s 与 %s 域名重复", s.Name, o.Name)
			}
		}
		director, host := s.proxy.Director, s.host
		s.proxy.Director = func(r *http.Request) {
			director(r)
			r.Host = host
			r.Header.Set("X-Forwarded-Host", host)
			r.Header.Set("X-Forwarded-Proto", "https")
			if ip := r.Header.Get("X-Client-IP"); ip != "" {
				r.Header["X-Forwarded-For"] = []string{ip}
			}
			r.Header.Del("X-Proxy-Key")
			r.Header.Del("X-Public-Host")
		}
		services = append(services, s)
		must(os.MkdirAll(shared(), 0o755))
		must(os.MkdirAll(filepath.Join(data, s.Name), 0o755))
		for _, d := range s.Dirs {
			must(os.MkdirAll(filepath.Join(data, s.Name, d), 0o755))
		}
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sig
		opMu.Lock()
		for _, g := range groups {
			mu.Lock()
			g.stopping = true
			mu.Unlock()
			stopGroup(g, "退出")
		}
		os.Exit(0)
	}()
	go monitor()
	startControl()

	if err := registerProjectCrons(); err != nil {
		log.Printf("[cron] 注册项目定时任务失败: %v", err)
	}

	if len(os.Getenv("PROXY_KEY")) < 16 {
		log.Fatal("请设置环境变量 PROXY_KEY(至少 16 位,与 Worker 一致)")
	}

	public := env("PORT", env("LISTEN_PORT", cfg.ListenDefault))
	log.Printf("启动器就绪,监听 0.0.0.0:%s,项目按需启动", public)
	must(http.ListenAndServe("0.0.0.0:"+public, serve(services)))
}
