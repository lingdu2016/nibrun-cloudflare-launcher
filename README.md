# Slash + ntfy + File Browser + any-listen + rclone 单应用部署

浏览器 → 项目域名(Cloudflare Worker)→ 平台唯一链接 → Go 启动器 → 127.0.0.1:端口

下面用 aaa.comz 代表平台链接,example.com 代表你的域名。

## 一、构建镜像
1. 建议新建一个 GitHub 仓库,把压缩包里的全部内容传到仓库根目录(包括隐藏的 .github 文件夹;
   网页传不上时用 Add file → Create new file,文件名输入 .github/workflows/docker.yml)。
2. versions.env 里的 SLASH_IMAGE、NTFY_VERSION 请沿用你已经验证可用的值。
3. 推送到 main 后,在 Actions 里等构建完成,摘要页会显示 ghcr.io/用户名/仓库名@sha256:…
4. 仓库或镜像为私有时,在 nibrun 配置拉取凭证,或把 Package 设为 Public。

## 二、nibrun 设置
| 字段 | 值 |
|---|---|
| Image reference | 上一步的 ghcr.io/…@sha256:… |
| Program | /app/launcher/launcher |
| Working directory | /app |
| HTTP port | 58091 |
| HTTP access | Public |

环境变量:

| 变量 | 说明 |
|---|---|
| PROXY_KEY | 随机长字符串(至少 16 位,可用 `openssl rand -hex 32`),与 Worker 相同 |
| SLASH_HOST | slash.example.com(只填域名,不带 https://) |
| NTFY_HOST | ntfy.example.com |
| FILES_HOST | files.example.com |
| ANYLISTEN_HOST | anylisten.example.com |
| ADMIN_PASSWORD | ntfy、File Browser、any-listen 的密码,建议 16 位以上(用户名默认 admin) |
| RCLONE_KOOFR_USER / RCLONE_KOOFR_PASSWORD_PLAIN | 可选,每日备份到 Koofr 用 |

不需要备份:把 config__projects.json 里 rclone 的 enabled 改成 false。

## 三、Cloudflare(二选一)
域名须已托管在 Cloudflare。子域名如果已有 DNS 记录,先删除。

### 方法 A:网页操作
1. Workers & Pages → Create → 从 Hello World 模板创建 → Deploy。
2. Edit code,用 worker/worker.js 的内容整个替换 → Deploy。
3. Settings → Variables and Secrets:
   - ORIGIN(Text)= https://aaa.comz
   - PROXY_KEY(Secret)= 与 nibrun 相同
4. Settings → Domains & Routes → Add → Custom domain,依次添加 slash、ntfy、files、anylisten 四个子域名。
5. 同一页面关闭 workers.dev 地址。

### 方法 B:命令行
先修改 worker/wrangler.toml 里的域名和 ORIGIN,然后:

    cd worker
    npx wrangler login
    npx wrangler deploy
    npx wrangler secret put PROXY_KEY

## 四、验证(按顺序)
1. 打开 https://ntfy.example.com/__gw/ping
   应显示 `ok host="ntfy.example.com" known=true`。其余域名同样检查。
2. 打开各项目,确认账号:
   - Slash:注册第一个账号(公开地址,别拖延)
   - ntfy:admin + ADMIN_PASSWORD
   - File Browser:admin + ADMIN_PASSWORD
   - any-listen:用 ADMIN_PASSWORD 登录
3. 等应用休眠后直接访问项目域名,确认能唤醒。
4. https://aaa.comz/slash、/ntfy、/files、/anylisten 会跳到对应域名。
5. 手机 ntfy 客户端的服务器地址改成 https://ntfy.example.com。

## 常见问题
| 现象 | 检查 |
|---|---|
| ping 显示 404 Not Found | 两边 PROXY_KEY 不一致,或平台没有传递自定义请求头 |
| known=false | *_HOST 与访问的域名不一致 |
| 打不开、522/502 类错误 | ORIGIN 是否正确;平台是否拦截 Worker 请求 |
| “启动中”一直刷新或启动失败 | 看 nibrun 日志 |
| “内存不足,请刷新页面” | 内存保护:刷新当前页面,会停掉闲置最久的项目 |

## 行为说明
- 项目闲置 4 分钟停止,合计内存预算 230 MB,见 config__projects.json 的 limits。
- ntfy 订阅长连接和 File Browser 事件连接不算活动;休眠期间客户端收不到推送。
- 开着的页面或客户端定期请求时,应用可能一直不休眠。
- 上传大小和请求次数受 Cloudflare Workers 套餐限制。
- File Browser 能管理 /app/data 下各项目的文件;数据库文件、config.yaml 和名为 filebrowser 的目录不显示。
- 内存预算下 any-listen(120)和 File Browser(90)可以同时运行,再开其他项目会停掉最久没用的。

## 添加项目 C
启动器源码、worker.js、工作流都不用改。

| 改哪里 | 做什么 |
|---|---|
| config__projects.json | groups 里登记内存;projects 里加一项(见下) |
| Dockerfile | 下载或复制程序到 /app/apps/c/,在 isolated 阶段加一条检查 |
| versions.env | 加版本号或镜像;Dockerfile 里声明对应 ARG |
| nibrun | 添加环境变量 C_HOST=c.example.com |
| Cloudflare | Worker 添加自定义域名 c.example.com(用 wrangler 的改 wrangler.toml) |
| config__c.yaml.tmpl | 仅当项目必须用配置文件时新建 |

config__projects.json 示例:

    "groups": { "c": { "memoryMB": 60 } }

    {
      "name": "c",
      "enabled": true,
      "port": 14660,
      "hostEnv": "C_HOST",
      "route": "/c",
      "args": [],
      "env": { "PORT": "14660" },
      "envPrefix": ""
    }

注意:
- name 同时是 /app/apps/ 下的目录名、程序名和数据目录名;没写 group 时也是分组名。
- 端口不能重复(已用:14500、14590、14610、14630、18081、58091),程序只监听 127.0.0.1。
- 项目让你填访问网址时,用 "https://${C_HOST}"。
- 有后台长连接的,把路径写进 ignore,避免一直不休眠。
- 需要 Node 之类运行时的,参考 anylisten 的 bin、workdir 写法;其他语言运行时要在 Dockerfile 里另外打包。

## 验证范围
已测(本地 Worker 运行时 + 启动器):File Browser v2.1.0-stable 的页面资源、登录、上传、列目录,域名分流和快捷跳转。
any-listen、Slash 在本地用替身程序测试;Docker 镜像构建和 nibrun 上的运行需要你部署确认。
