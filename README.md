# nibrun-stack

一个镜像里放多个项目,只用平台提供的一个链接;按域名分流,按需启动,并带每日自动备份。

    浏览器 → 项目域名(Cloudflare Worker)→ 平台链接 → Go 启动器 → 127.0.0.1:端口 → 项目

每个项目独占一个域名的根路径 `/`。下文用 `example.nibrun.com` 代表平台链接,`example.com` 代表你的域名。

## 目录

1. [在 nibrun 中部署](#在-nibrun-中部署)
2. [GitHub 自动部署授权](#github-自动部署授权)
3. [在 Cloudflare 中部署](#在-cloudflare-中部署)
4. [路由与内置项目](#路由与内置项目)
5. [已占用的路径、名称和端口](#已占用的路径名称和端口)
6. [环境变量与前缀规则](#环境变量与前缀规则)
7. [定时任务与每日备份](#定时任务与每日备份)
8. [升级版本](#升级版本)
9. [增加项目 C](#增加项目-c)
10. [已知行为与限制](#已知行为与限制)
11. [客户端地址速查](#客户端地址速查)

---

## 在 nibrun 中部署

在 nibrun 的 **Container image** 表单里填写:

| 字段 | 填写内容 |
| --- | --- |
| **Image reference** | `ghcr.io/用户名/仓库名@sha256:<64位摘要>` |
| **Program** | `/app/launcher/launcher` |
| **Working directory** | `/app` |
| **HTTP port** | `58091` |
| **HTTP access** | `Public` |

环境变量:

| 变量 | 填写内容 |
| --- | --- |
| `PROXY_KEY` | 随机字符串,至少 16 位(可用 `openssl rand -hex 32`),与 Worker 一致 |
| `SLASH_HOST` | `slash.example.com` |
| `NTFY_HOST` | `ntfy.example.com` |
| `FILES_HOST` | `files.example.com` |
| `ANYLISTEN_HOST` | `anylisten.example.com` |
| `ADMIN_PASSWORD` | ntfy、File Browser、any-listen 的密码,建议 16 位以上 |
| `ADMIN_USERNAME` | 可选,默认 `admin` |
| `RCLONE_KOOFR_USER` | 备份用的 Koofr 登录邮箱 |
| `RCLONE_KOOFR_PASSWORD_PLAIN` | Koofr 应用专用密码原文 |

`*_HOST` 只填域名,不带 `https://`、端口和路径。

### 镜像注意事项

* 只用纯摘要格式,不要写成 `:tag@sha256:<digest>` 的混合格式。
* 自动部署要求镜像公开:在 GitHub 的 Packages 里把镜像设为 Public。
* 推送到 `main` 且 `Dockerfile`、`versions.env`、带 `__` 的文件或工作流有改动时,GitHub Actions 自动构建并按摘要部署;只改 README 不构建;手动部署时需自己换摘要。
* 部署后先验证数据是否持久:上传一个文件,重新部署,确认文件和账号还在。

---

## GitHub 自动部署授权

首次推送只构建镜像,不部署。用 Actions 摘要页里的镜像引用在 nibrun 创建应用后,授权一次。

在 GitHub Codespaces 终端执行:

```bash
# 1. 安装 Nibrun CLI
curl -fsSL https://nibrun.com/install.sh | sh
export PATH="$HOME/.local/bin:$PATH"

# 2. 登录:打开提示的网址,输入验证码并确认
nib login

# 3. 授权(<应用名> 换成 nibrun 上的应用名,不保留尖括号)
nib apps github-workflows set \
  --app <应用名> \
  --repository "$GITHUB_REPOSITORY" \
  --workflow deploy.yml
```

4. 复制输出中 `app:` 后面的 ID。
5. 填到 `.github/workflows/deploy.yml` 的 `APP_ID: ''` 引号内,提交后自动部署。

仓库名由工作流和 Codespaces 自动获取,不用手填。应用名可用 `nib apps list` 查看。更换应用时重新授权并修改 `APP_ID`。

---

## 在 Cloudflare 中部署

前提:域名已托管在 Cloudflare。四个子域名如果已有 DNS 记录,先删除。不需要 Tunnel。

### 方法 A:网页操作

1. Workers & Pages → Create → Hello World → Deploy。
2. Edit code,整个替换为下面的代码 → Deploy。

```js
// 浏览器 → 本 Worker(项目域名)→ 平台唯一链接 → Go 启动器
export default {
  async fetch(request, env) {
    const url = new URL(request.url);
    const origin = new URL(env.ORIGIN);

    const target = new URL(origin);
    target.pathname = url.pathname;
    target.search = url.search;

    const upstream = new Request(target, request);
    upstream.headers.set('X-Public-Host', url.host);
    upstream.headers.set('X-Proxy-Key', env.PROXY_KEY);
    upstream.headers.set('X-Client-IP', request.headers.get('CF-Connecting-IP') || '');

    // no-store 很重要:各项目的上游地址相同,缓存会串项目
    const response = await fetch(upstream, { redirect: 'manual', cache: 'no-store' });

    const location = response.headers.get('Location');
    if (location && response.status >= 300 && response.status < 400) {
      const to = new URL(location, target);
      if (to.host === origin.host) {
        to.protocol = url.protocol;
        to.host = url.host;
        const headers = new Headers(response.headers);
        headers.set('Location', to.href);
        return new Response(null, { status: response.status, headers });
      }
    }
    return response; // 原样返回,WebSocket 和 SSE 也适用
  },
};
```

3. Settings → Variables and Secrets:
   * `ORIGIN`(Text)= `https://example.nibrun.com`
   * `PROXY_KEY`(Secret)= 与 nibrun 相同
4. Settings → Domains & Routes → Add → **Custom domain**,依次添加 `slash`、`ntfy`、`files`、`anylisten` 四个子域名。DNS 记录会自动生成。
5. 关闭 `workers.dev` 地址。

### 方法 B:命令行

修改 `worker/wrangler.toml` 里的域名和 `ORIGIN`,然后:

```bash
cd worker
npx wrangler login
npx wrangler deploy
npx wrangler secret put PROXY_KEY
```

### 部署后验证

1. 打开 `https://ntfy.example.com/__gw/ping`,应显示 `ok host="ntfy.example.com" known=true`。其余域名同样检查。
2. 打开 Slash 注册第一个账号(地址是公开的,不要拖延),再登录其他项目。
3. 等应用休眠后直接访问项目域名,确认能唤醒。

| 现象 | 检查 |
| --- | --- |
| ping 显示 404 | 两边 `PROXY_KEY` 不一致,或请求头没有传到 |
| `known=false` | `*_HOST` 与访问的域名不一致 |
| 521/522/502 类错误 | `ORIGIN` 是否正确,平台是否拦截 Worker 请求 |
| “启动中”一直刷新 | 看 nibrun 日志 |

---

## 路由与内置项目

| 项目域名 | 平台链接快捷跳转 | 项目 |
| --- | --- | --- |
| `slash.example.com` | `example.nibrun.com/slash` | Slash(短链接) |
| `ntfy.example.com` | `example.nibrun.com/ntfy` | ntfy(通知) |
| `files.example.com` | `example.nibrun.com/files` | File Browser,根目录是 `/app/data` |
| `anylisten.example.com` | `example.nibrun.com/anylisten` | any-listen 音乐播放器,可访问 `files` 目录 |
| 无网页 | 无 | `rclone`,只做定时备份 |

没有正确密钥的请求只能使用上面的快捷跳转,其余返回 404。

---

## 已占用的路径、名称和端口

### 路径

| 位置 | 路径 | 用途 |
| --- | --- | --- |
| 平台链接 | `/slash`、`/ntfy`、`/files`、`/anylisten` | 快捷跳转 |
| 平台链接 | `/sw.js` | 清理旧版本残留的 Service Worker |
| 各项目域名 | `/__gw/ping` | 链路自检,不启动项目 |
| 各项目域名 | `/favicon.ico`、`/robots.txt`、`/.well-known/…`、`/apple-touch-icon…` | 不唤醒休眠的项目 |

项目域名下的其他路径全部归该项目,项目之间不会冲突。ntfy 的主题 `backup` 用于接收备份通知。

### 端口

| 端口 | 谁占用 |
| --- | --- |
| `58091` | 启动器对外入口 |
| `14500` | 启动器控制入口,只监听 `127.0.0.1` |
| `14590` | ntfy |
| `14610` | Slash |
| `14630` | any-listen |
| `18081` | File Browser |
| `14650` 起 | 新项目使用 |

### `/app/data` 下的文件夹

| 文件夹 | 用途 |
| --- | --- |
| `files` | 共享文件区,音乐放在 `files/music/` |
| `slash`、`ntfy`、`filebrowser`、`anylisten` | 各项目数据 |
| `rclone` | `rclone.conf`、`backup.conf` 和任务锁 |

新项目的 `name` 就是数据文件夹名,不能重复,不含空格、点和斜杠。

---

## 环境变量与前缀规则

* **全局变量**:`ADMIN_USERNAME`、`ADMIN_PASSWORD`、`LISTEN_PORT`(默认 `58091`,需与 HTTP port 一致)。
* **项目独有变量**:写成 `项目名大写_原变量名`,启动器去掉前缀后交给项目。
* **例外**:`slash`、`ntfy`、`filebrowser`、`rclone` 设置了 `"envPrefix": ""`,不做前缀转换。
* `config__projects.json` 里 `env` 设置的值优先。`NTFY_BASE_URL` 会由 `NTFY_HOST` 自动生成,不用填。
* `PROXY_KEY` 不会传给子项目。
* 使用前缀转换的项目,`项目名_HOST` 也会以 `HOST` 传给它。项目会读取 `HOST` 时,要设置 `"envPrefix": ""`。

---

## 定时任务与每日备份

### 当前的定时任务

| 项目 | 时间(UTC) | 中国时间 | 执行内容 |
| --- | --- | --- | --- |
| `rclone` | `0 19 * * *` | 每天 03:00 | `launcher backup`,备份数据到 Koofr |

Slash、ntfy、File Browser、any-listen 目前没有配置定时任务。

### 运行方式

* 启动器每次启动时,把 `config/projects.json` 里的 `cron` 写进平台任务表,并保留其他来源的任务。
* 到点时平台唤醒应用,执行对应任务。
* 文件锁防止同一任务重叠运行。
* 平台限制:每个应用最多 10 个任务;错过不补跑,失败不重试;重新部署后任务表清空,启动器启动时重新注册。部署后请访问一次项目,并在日志里确认没有 `[cron]` 注册失败。

### 添加定时任务

在项目里加 `cron` 数组:

```json
"cron": [
  { "schedule": "0 */6 * * *", "args": ["任务参数"] }
]
```

| 字段 | 说明 |
| --- | --- |
| `schedule` | 五段 Cron 表达式,UTC |
| `bin` | 可选,默认是项目自己的程序 |
| `args` | 参数,`${DATA}` 展开为数据目录 |
| `env` | 可选,只对该任务生效 |

只有任务、没有网页的工具,加 `"cronOnly": true`,不需要端口、域名和内存登记。

### 每日备份:rclone

配置文件在 `/app/data/rclone/`,首次启动自动生成,用 File Browser 打开 `rclone` 文件夹即可编辑。账号密码只放在 nibrun 环境变量里,不要写进这两个文件。

| 设置(`backup.conf`) | 默认值 |
| --- | --- |
| `enabled` | `yes` |
| `remote` | `koofr:nibrun-backup` |
| `exclude` | `filebrowser/tmp/**` |
| `history_remote` | `koofr:nibrun-backup-history` |
| `history_keep_days` | `30` |
| `pause_projects` | `yes` |
| `notify_topic` | `backup` |
| `dry_run` | `no` |

* **密码**:变量名带 `_PLAIN` 表示原文,启动器会转换成 rclone 要求的格式。不要同时设置带和不带 `_PLAIN` 的两个变量。
* **流程**:暂停所有项目 → `rclone copy`(不删除远端文件)→ 清理过期历史版本 → 恢复项目 → 发 ntfy 通知。
* **日志**:写到 `/app/data/rclone/backup.log`,同时输出到 nibrun 应用日志。在 File Browser 打开 `rclone` 文件夹查看;超过 1 MB 轮换为 `backup.log.1`;时间为 UTC;日志文件不上传到备份端。
* **测试**:把 `schedule` 临时改为几分钟后,`dry_run = yes`,部署后看 `[cron]`、`[backup]` 日志。通过后改回。
* **不需要备份**:把 `rclone` 的 `enabled` 改为 `false`。
* **恢复**:从 Koofr 下载文件,在对应项目休眠时用 File Browser 上传回原位置。

---

## 升级版本

修改 `versions.env` 后推送,工作流会自动构建并部署。升级前先备份 `/app/data/`。

| 变量 | 类型 |
| --- | --- |
| `FILEBROWSER_VERSION`、`NTFY_VERSION`、`RCLONE_VERSION` | Release 版本号 |
| `ANYLISTEN_IMAGE`、`SLASH_IMAGE` | 完整镜像引用,建议固定摘要 |

---

## 增加项目 C

只改 `config__projects.json`。构建时 `scripts__install.sh` 按 `install` 字段安装程序。

### 1. 登记内存

在 `groups` 里加:

```json
"c": { "memoryMB": 60 }
```

### 2. 在 `projects` 里加一段

单个静态程序:

```json
{
  "name": "c",
  "enabled": true,
  "install": { "url": "https://github.com/作者/c/releases/download/v1.0.0/c-linux-amd64" },
  "port": 14650,
  "hostEnv": "C_HOST",
  "route": "/c",
  "args": ["--port", "14650", "--data", "${DATA}/c"],
  "env": { "BASE_URL": "https://${C_HOST}" },
  "envPrefix": ""
}
```

Node 项目(从官方镜像复制构建好的目录):

```json
{
  "name": "c",
  "enabled": true,
  "install": { "image": "作者/c@sha256:摘要", "path": "/server" },
  "port": 14650,
  "hostEnv": "C_HOST",
  "route": "/c",
  "bin": "/usr/bin/node",
  "workdir": "app",
  "args": ["index.js"],
  "env": { "PORT": "14650", "DATA_PATH": "${DATA}/c" },
  "envPrefix": ""
}
```

`args`、`env` 里的参数名只是示例,以项目文档为准。

### install 写法

| 字段 | 说明 |
| --- | --- |
| `url` | 下载地址。支持单个程序、`.tar.gz`、`.tgz`、`.tar.xz`、`.zip` |
| `image` | 镜像引用,建议固定摘要。与 `url` 二选一 |
| `path` | 压缩包或镜像内的路径。文件 = 单个程序;目录 = 整个项目。压缩包和镜像必填 |
| `sha256` | 可选,校验下载文件 |

### 可选字段

| 字段 | 说明 |
| --- | --- |
| `requireEnv` | 必填变量及最小长度,如 `{ "C_PASSWORD": 8 }`。密码不要写进文件 |
| `ignore` | 后台长连接路径,避免一直不休眠 |
| `cron` | 定时任务,不填就不运行。Node 项目的 `args` 先写脚本名 |

### 3. 提交前

* 先在 nibrun 添加 `C_HOST` 和必填变量,在 Cloudflare Worker 添加域名。**缺少 `C_HOST` 时整个应用会启动失败。**
* 提交后工作流自动构建部署。
* 手动把域名、快捷路径、端口、数据目录和定时任务补进本 README。

### 支持范围

* 单个程序须是静态编译的 linux/amd64 程序。
* Node 项目须已构建好(含依赖),版本与镜像里的 Node 兼容;原生模块须能在 Alpine(musl)上运行。
* Python、Java 等要先在 `Dockerfile` 里加运行环境。
* 构建通过不代表能运行,部署后访问一次确认。

---

## 已知行为与限制

* 项目访问时才启动,闲置 4 分钟停止。
* 内存预算 230 MB,不够时停掉最久没用的项目。页面提示“内存不足”时刷新即可。
* ntfy 的持续订阅连接不唤醒项目,也不算活动;休眠期间客户端收不到推送。带 `poll=1` 的查询和发布请求会唤醒。
* any-listen 页面保持长连接时会一直算作活动。
* 备份期间应用暂停,访问者看到“正在备份数据”。
* File Browser 不显示数据库文件、`config.yaml` 和名为 `filebrowser` 的目录;`files/music` 能浏览但不建索引。
* File Browser、ntfy 的管理员密码每次启动按 `ADMIN_PASSWORD` 重置。
* 上传大小和请求次数受 Cloudflare Workers 套餐限制。
* 只适用于 nibrun。

---

## 客户端地址速查

| 用途 | 地址 |
| --- | --- |
| Slash | `https://slash.example.com/` |
| ntfy 网页端、手机客户端服务器地址 | `https://ntfy.example.com` |
| ntfy 发布主题 | `https://ntfy.example.com/主题名`(需要账号) |
| File Browser | `https://files.example.com/` |
| WebDAV | `https://files.example.com/dav/data/`(密码用 API token) |
| any-listen | `https://anylisten.example.com/` |
