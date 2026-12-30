# DurLinks-demo · 链接仓库

[README.md](README.md)

把散落在浏览器书签、聊天记录、Excel 里的链接收进一个自己的仓库：**用户端免登录搜索，管理端集中整理**。数据完全在自己手里，支持 SQLite / PostgreSQL 双后端，**单个 Go 二进制**同时提供用户端（8789）与管理端（8788）。

- 用户端：关键词 / 分组 / 平台 / 标签 / 来源筛选，卡片式布局，手机可用
- 管理端：链接增删改、发布库、分组标签、Excel / 浏览器书签 / OPML 导入、OPML 导出（只含标题/链接/分组，完整备份请用数据包导出）、AI 补料（摘要 + 标签）、站点图标（favicon）、用户与 MFA
- 记忆点：每条链接可带仅管理员可见的一句话记忆点/内部备注（≤500 字，管理端可搜索、发布列表标题下小字显示，AI 识别时会生成草稿供确认）；前台、RSS/OPML 与普通 Excel 导出均不含，只有整站数据包包含——请勿公开分享数据包
- 人工可用标记：探针总失败但人工能打开的链接（人机验证/登录墙/地区限制）可由管理员标记为人工可用——前台显示检测可用、后续探针结论不再覆盖（只记检测历史）、不会被自动隐藏，自动隐藏的灰链标记后恢复显示（手动隐藏不受影响）；可单条/批量标记与取消，编辑表单带开关，改 URL 自动清标记；标记人与时间仅管理端可见，普通 Excel 导出不含、整站数据包包含并可恢复
- 精选频道：给链接加星进入跨发布库的精选 Tab（前台 Tab 与管理端侧栏带数量角标，普通前台卡片带 ⭐ 精选徽记），发布列表可勾选批量加星/取消（幂等，重复操作不打乱顺序），管理端精选视图可用上移/下移手动排序（手动序优先，未手动排序的按加星时间新→旧，已有手动序时新加星追加到末尾）；前台 Tab、API 与精选 RSS 共用同一顺序
- RSS：前台公开订阅最新收录 / 精选 / 热门三条 feed（`/rss.xml`、`/rss.xml?featured=1`、`/rss.xml?hot=1`）
- 一键收藏（bookmarklet）：任务中心把「⭐ 收藏到 DurLinks」拖到书签栏，在任意网页点击即弹出收藏页（预填标题/链接、可选发布库、重复提示），确认后生成识别任务，AI 补全后在任务中心导入；未登录先登录（含 MFA）再自动回跳收藏页
- 疑似重复提示：导入（Excel/书签/OPML/AI 接入/识别任务/数据包）、新建链接与投稿时，URL 变体（http/https、www.、尾斜杠、utm/fbclid/gclid 等跟踪参数、默认端口、fragment）命中已有链接只提示疑似重复（报告含已有标题与链接），不自动跳过、不拦截；精确重复照旧跳过/409
- 历史与审计：每条链接的检测历史保留 90 天（编辑弹窗内查看、检测列表行「历史」按钮）；管理端审计日志的审计范围为管理端写操作（及登录成功/失败），仅超级管理员可见、保留 180 天，可按操作者 / 动作 / 日期范围筛选；热门榜可按累计点击（`?hot=1`）或本周点击（`?hot=week`，近 7 天）排序，管理端链接列表点击列同时显示近 7 天点击
- 主题与站点品牌：四套主题（品牌奶油 / 经典蓝白 / 深色 / 薄荷清新）——超级管理员可改全站主题也可改自己的，普通管理员只能改自己的，个人主题优先于全站、个人为空则跟随全站，前台访客只看全站主题；系统设置改为标签页式，站点信息（名称 / 简称 / 副标题 / 联系方式 / ICP 备案号 / 版权，超级管理员可写，未设置保持内置默认）与个人设置（并入子标签）都在里面；Logo / favicon 可上传替换全站（前台 / 管理端 / 登录 / MFA 一起换），可一键恢复内置图标；数据导出（Excel / OPML / 整站数据包）仅超级管理员可用，普通管理员无导出入口
- 链接内容变更监测：服务端检测时顺带记录页面标题与落地域名，标题大改、跳转到新域名、变成停放页时在管理端标「内容已变」（含原因与时间），前台不暴露；管理员核对后可「确认无误」把当前内容更新为新基线，标记自动清除需有恢复证据（标题回到与基线相似 / 域名回基线 / 停放标记消失），不会因一轮没读到标题就误清
- 操作撤销：批量 / 单条删除、隐藏、移动、加星、复制、分组改名后给出 30 秒撤销条；撤销按字段级恢复（只恢复该操作改动的字段），期间被他人改动过的行跳过并计数，不会覆盖并发编辑，也不会把已审核通过的投稿打回待审核
- 导入预演（dry-run）：Excel / 书签 / OPML / 整站数据包 / 识别任务正式导入前可先预演，出新增 / 重复跳过 / 失败报告（「其中可替换自动隐藏 N 条」是重复跳过的子项，导入后另行确认替换）；预演零写入、不写审计，数字口径与正式导入共用同一条管线
- 投稿 AI 采用：投稿审核时 AI 识别结果按字段勾选采用（全选 / 取消、长字段折叠、覆盖 / 追加两种模式），识别可补版本 / 备注 / 提取码 / 有效期 / 附属链接（页面未明示则留空，不编造）；识别预览服务端持久化，关掉弹窗再开还在；手工编辑优先于 AI 采用。LLM 设置页有「一键检测」，逐个服务商用其当前所选模型真实发一次请求验证可用性
- 前台收纳箱：访客可把链接收进本地收纳箱（浏览器本地存储，单箱上限 200 条），导出文本 / 浏览器书签文件，或生成服务端短码分享页（只存链接 id，查看时按公开可见性复检，分享后被隐藏 / 删除的链接自动消失）；生成分享每 IP 每日限次（默认 10 次，超级管理员可改，0 为不限），收纳箱有总开关，分享链接有效期可设（默认 90 天）
- 前台管控：超级管理员可开关投稿入口、公告栏、精选 / 热门 Tab、RSS，并设置每页条数、默认排序与维护模式（维护期前台页面与公开接口统一返回维护提示，点击信标不计数，管理端不受影响）；开关关掉后手拼参数（如 `?sort=hot`、`/rss.xml?hot=1`）同样不生效
- 审计与精选管理：审计日志有独立页（仅超级管理员），可按操作者 / 动作 / 日期筛选并导出 CSV（导出文件不含本次导出动作本身）；管理端有精选管理弹窗集中加星 / 取消 / 排序。管理端弹窗统一规则：ESC 或关闭按钮关闭，点击空白处不关闭，防误触丢表单
- 问题反馈与通知矩阵：访客可在前台反馈失效链接；管理员按「事件 × 渠道」矩阵配置通知（哪些事件发钉钉 / 邮件），不再是每渠道一个总开关。投稿审核在「前端管理」页
- 前台三语：前台可切换简体中文 / English / 繁體中文，超级管理员设全站默认语言，访客可本地覆盖。筛选下拉可搜索，关键词多词任意顺序匹配，长标题可原地展开，卡片可复制名称 / 链接
- API Token 与接口文档：管理员可为原生客户端创建 API Token（名称 / 备注 / 有效期含长期、只读或可写、权限跟随账号角色、敏感操作仍需输密码；只存哈希、明文只显示一次）。完整 HTTP API 见 [docs/API.md](docs/API.md)，含供客户端用的公开接口 `GET /api/site-info`、`GET /api/version`，点击统计区分客户端渠道
- 列表内审核与标记：发布管理 / 精选频道 / 分组管理里待审核投稿的「更多」有「去审核」，原地弹窗处理不跳页；三处列表均可单条与批量「标记可用 / 标记失效」（人工可用标记），批量结果逐行如实反映（被跳过的行界面不翻转）
- 标签 / 分组批量输入：链接编辑时标签、分组、平台可粘贴多行或用 `#` 分隔批量生成（`#标签1#标签2` 无空格也可，`#` 一律去除，新名称保存时进分类字典）；内部含空格的值原样保留、只按名称提醒，不自动修改
- 部署：**无运行时依赖**，编译出一个二进制丢到 Linux / Windows 机器上就能跑
- 默认管理员：**`admin`**；初始口令首次启动时随机生成，写在 `data/admin-initial-password.txt`（不进日志）

> 版本 v1.9.1 · 用户端与管理端均由 Go 服务端直接渲染（`Web.Mode=go`、`Web.AdminMode=go`），不依赖静态站产物。
>
> v1.9.1 之后更新（未发版，版本号仍为 1.9.1）：四套主题（全站 / 个人两级、个人优先）、系统设置标签页改版与站点信息、Logo / favicon 上传全站替换、数据导出收紧为仅超级管理员、链接内容变更监测（标题大改 / 跳新域名 / 停放页标记）、批量与单条操作 30 秒撤销、导入预演 dry-run、投稿 AI 按字段勾选采用（覆盖 / 追加）与识别预览持久化、LLM 一键检测、前台收纳箱与短码分享页、前台管控（投稿 / 公告 / 精选热门 Tab / RSS 开关、每页条数、默认排序、维护模式）、审计日志独立页与 CSV 导出、管理精选弹窗、弹窗 ESC 关闭规则；其后又有问题反馈与事件 × 渠道通知矩阵、前台三语（简 / EN / 繁）与可搜索筛选下拉、多词任意顺序搜索、API Token 与 [docs/API.md](docs/API.md) 接口文档及供原生客户端用的公开 site-info / version 接口、发布 / 精选 / 分组三处列表的原地「去审核」与单条+批量标记可用 / 失效、标签 / 分组 / 平台多行与 `#` 分隔批量输入。细节见上方功能清单。
>
> v1.9.0 更新：大版本整合——精选频道与点击统计热门榜、发布库全站显示/隐藏（全面隔离）、检测任务目标快照与重复提交去重、灰链批量重检、分组/标签/平台/链接形式空项检测与清理、投稿审核编辑、MFA 两步登录、全站新品牌图标（前台/管理端/登录/MFA）、管理端长列表滚动保持。分类引用计数统一为一条规则（全部未删除链接，含全站隐藏库与待审核投稿），空检测、删除复检与大小写合并共用。
>
> v1.8.35 更新：链接名称前的小图标改为站点自己的 favicon。保存链接（新建 / 编辑）后由后台解析页面 `<head>` 里的 `<link rel="icon">`（向量与大尺寸优先）并退回 `/favicon.ico`，每个候选都要真正拿到图片字节才算成功，结果写入新增的 `Links."IconUrl"`；历史数据在发布管理点「补图标」即可批量补齐（勾选只补勾选的，未勾选按最久未尝试的 200 条），同一域名 30 分钟内只抓一次。URL 无效（含磁力 / ed2k / thunder）、站点拒绝抓取或 6 秒超时都不会影响保存与既有交互，列表自动回落到原来的来源字母徽标；编辑链接只在换站点时清除旧图标，只改标题不会重复出网；图片加载失败时同样露出字母占位。另：检测未通过的链接（失效 / 异常 / 无法访问 / 超时）整行标浅灰底并带「检测未通过」提示，和能打开的链接区分开；受限（401/403）与未检测不涂灰。
>
> v1.8.34 更新：任务中心新增「链接检测」。支持三种触发方式：手动（检测全部 / 检测选中 / 重检失败项 / 单行检测，后台执行带进度）、定时（周期可选 6/12/24/72/168 小时，后台自动跑）、AI 辅助（对异常行分析原因并给修复建议，可设置检测后自动分析）。结果直接写在链接上，状态分为 有效 / 失效 / 受限 / 异常 / 超时 / 无法访问 / 不支持 / 未检测，可按状态筛选；定时检测发现异常会通过已配置的钉钉 / 邮件通知（手动检测只在页面提示）。检测列表默认按发布库分组总览：每组显示总数 / 异常 / 未检测、异常优先的前 20 条和“查看该库全部”入口，并支持发布库筛选与跨组勾选；发布管理的「操作」列也可直接单条检测，列表新增独立的「检测」状态列展示结果与错误。探针优先 HEAD，仅在 400/403/405/501 时回退 2 KiB Range GET，最多跟随 5 次重定向、单条总预算 12 秒；408/504 与网络超时均记为超时，重定向或网络错误不再重复发 GET，错误信息不保存完整请求 URL。
>
> v1.8.33 更新：投稿编号不再是顺序号 `S000123`，改为 `S{年月日}` + 4 位随机数字（如 `S202612031842`），提交时生成并存入 `Submissions."Code"` 字段 —— 编号不再暴露站点收到多少投稿；历史批次启动时按其 `CreatedAt` 一次性回填编号，已有编号永不重写。二进制支持 `durlinks-server --version` 查看版本号（与后台左下角角标同源，不会再对不上）。
>
> v1.8.32 更新：导入链接遇到「安全验证 / Just a moment / 验证码」等反爬页面时，不再把验证页当成站点内容识别 —— 验证页会被丢弃，改由模型根据自身对该站点的了解填写用途与功能（摘要标记 `summaryFrom=ai`）；模型仍输出验证措辞时会被清洗（标题回退为域名、摘要置空），未配置 LLM 的任务路径同样跳过验证页。写入字段与导入流程完全不变，任务可正常预览、编辑、导入。另修复投稿管理的表格布局：统计卡片的 `display:grid` 样式误作用于投稿批次 / IP 统计表格，导致内容列被压成一个字符宽、URL 逐字竖排，表格现已改用独立的 `sub-batch` 类恢复正常。
>
> v1.8.31 更新：任务中心可直接「下发导入任务」，弹窗里粘贴链接并选择发布库（默认发布库），提交即走后台识别；识别完成后任务行上就有「导入」按钮，不必先点预览；每行新增复选框（识别中/已导入不可勾选），支持全选与「批量导入」，一次把多个任务各自导入到自己的发布库。
>
> v1.8.30 更新：AI 识别先读网页源码（`<title>`、`description`、`og:*`、关键词、`<h1>`）再交给模型，粘贴一个裸域名也能得到真实标题与摘要，不再出现空内容。识别改为后台任务：提交后可直接关掉弹窗，到侧栏「任务中心」（发布管理下方）查看进度、预览、修改、删除，或导入到指定发布库；任务默认导入提交时所在的发布库，预览复用「新建链接」的编辑表单。
>
> v1.8.29 更新：GitHub 链接先读取仓库 About 再识别，About 直接作为摘要写入 —— 模型失败、返回空、甚至完全没配 LLM 时同样可用。识别失败会给出真实原因：逐行标注模型超时、无法连接、密钥错误、限流、额度不足、上游 5xx、空输出、非法 JSON，以及反向代理的 `HTTP 502/504`（以前会被吞成一句「识别失败」）；每行识别限时 25 秒，避免前置反代先把响应切断。链接形式恢复为可输入的下拉框，新输入的形式 / 分组 / 平台会在保存时补进下拉选项。v1.8.28 的审查修复已并入本版本，完整清单见 `docs/VERSION.md`。

---

## 一、快速开始（3 分钟）

### 1. 编译

需要 Go 1.27+（仓库 `go.mod` 指定；Go 会自动下载对应 toolchain）。

```bash
# 本机平台编译：Linux/macOS 产物 run/durlinks-server，Windows 为 run/durlinks-server.exe
bash deploy/go/build-local.sh
```

要部署到 Linux 服务器，用交叉编译脚本（产物是静态二进制，拷过去就能跑）：

```bash
bash deploy/go/build-linux.sh          # amd64，产物 dist/durlinks-server-linux-amd64
bash deploy/go/build-linux.sh arm64    # ARM 服务器
```

### 2. 配置（可跳过）

**首次启动时如果没有 `appsettings.json`，程序会自动生成一份并写入 48 位随机 JWT 密钥**，所以解压就能直接跑。只有要改端口、放开局域网访问时才需要编辑它：

```json
{
  "Database": { "Provider": "sqlite", "Path": "data/durlinks.db" },
  "Kestrel": { "Host": "localhost" },
  "Ports": { "Public": 8789, "Admin": 8788 },
  "Web": { "Mode": "go", "AdminMode": "go" },
  "Jwt": { "Secret": "首次启动自动填入的随机串" }
}
```

- 想自己指定密钥：`openssl rand -base64 48`，填进 `Jwt:Secret`（≥32 位；写短了程序会报错而不是悄悄替换）
- 默认只监听回环 `localhost`；对外开放才显式把 `Kestrel:Host` 改成 `0.0.0.0`（更推荐只绑本地、用反代暴露，此时 `Security:BehindProxy` 必须设为 `true`，见 4.5）
- 配置文件用记事本存成 UTF-8 带 BOM 也能读
- 所有配置项都能用环境变量覆盖，见第三节
- `appsettings.example.json` 只是参考模板，改它不会被读取

### 3. 启动

```bash
cd run
./durlinks-server          # Windows：durlinks-server.exe
```

Windows 发布包更省事：解压后**双击 `start.bat`**，服务启动约 1 秒后转入后台，**关闭窗口不影响运行**；停止服务双击 `stop.bat`。要盯着日志调试就用 `start.bat fg`（前台模式，关窗口即停）。

- 用户端：<http://localhost:8789>（免登录）
- 管理端：<http://localhost:8788> → 账号 `admin`，密码见 `data/admin-initial-password.txt`
- 数据库：`data/durlinks.db`（SQLite，首次启动自动建库并写入默认管理员）
- 首次启动会打印「已生成随机 JWT 密钥并写入 …」，生成的 `appsettings.json` 相当于密钥文件，别外传
- 想自定初始口令就设 `DURLINKS_ADMIN_PASSWORD`；不设则随机生成并落盘
- Windows 后台模式的日志写在 `logs/server.log`（窗口关掉后唯一能看到日志的地方）

看到两个端口都起来就完事了。不需要额外运行时，也不需要静态站目录。

---

## 二、目录结构

| 路径 | 说明 |
|---|---|
| `src/Durlinks.GoServer` | **全部**：Go 服务端，单二进制，SSR 用户端 + 管理端 |
| `web/` · `webadmin/` | Go 服务端内嵌的前端模板与静态资源（`go:embed`，位于 `src/Durlinks.GoServer/` 下） |
| `deploy/go/` | Go 构建与本地启动脚本 |
| `deploy/windows/` | Windows 一键启动脚本（GBK/ANSI 编码，含端口守卫） |
| `deploy/` | Go 版 Dockerfile / Compose / systemd 单元 |
| `docs/` | 数据库配置、版本记录、API 接口文档（`docs/API.md`） |

技术栈：Go · `net/http` + `html/template` + `go:embed` · SQLite（modernc）/ PostgreSQL（pgx）· JWT + 口令哈希。

---

## 三、配置项

配置文件：`appsettings.json`（放在二进制同目录），环境变量优先级更高。

| JSON 键 | 环境变量 | 默认 | 说明 |
|---|---|---|---|
| `Database:Provider` | `DURLINKS_DB_PROVIDER` | `sqlite` | `sqlite` 或 `postgres` |
| `Database:Path` | `DURLINKS_DB_PATH` | `data/durlinks.db` | SQLite 路径（相对程序目录） |
| `ConnectionStrings:Postgres` | `DURLINKS_POSTGRES` | — | PostgreSQL 连接串；`postgres://…` 与 `Host=x;Port=5432;…` 两种写法都支持 |
| `Kestrel:Host` | `DURLINKS_HOST` | `localhost` | 默认只绑回环；对外服务才显式设 `0.0.0.0` |
| `Ports:Public` / `Ports:Admin` | `DURLINKS_PORT_PUBLIC` / `DURLINKS_PORT_ADMIN` | `8789` / `8788` | 用户端 / 管理端端口 |
| `Jwt:Secret` | `DURLINKS_JWT_SECRET` | 自动生成 48 位随机串 | 生产建议自行指定 ≥32 位随机串 |
| `Web:Mode` / `Web:AdminMode` | — | `go` | `go`=服务端渲染；`static`=托管旧静态站 |
| `Security:BehindProxy` | `DURLINKS_BEHIND_PROXY` | `false` | 反代场景必须设为 `true`；信任可信来源的 `X-Real-IP` / `X-Forwarded-For` / `X-Forwarded-Proto` |
| `Security:TrustedProxies` | `DURLINKS_TRUSTED_PROXIES` | 空（仅回环地址） | 允许改写客户端 IP 头的代理 IP / CIDR，逗号分隔 |
| `Security:CookieSecure` | `DURLINKS_COOKIE_SECURE` | 自动 | 强制下发 Secure cookie（HTTPS 场景） |
| `StaticFiles:UserDir` / `StaticFiles:AdminDir` | `DURLINKS_STATIC_USER` / `DURLINKS_STATIC_ADMIN` | `wwwroot-user` / `wwwroot-admin` | `Web.Mode=static` 时的旧静态站目录 |
| `Database:SeedXlsx` | `DURLINKS_SEED_XLSX` | — | 首次启动可选的 xlsx 种子文件 |
| `DURLINKS_ADMIN_PASSWORD` | 同左 | 首次启动随机生成 | 仅首次建库生效；不设时写入 `data/admin-initial-password.txt` |
| `DURLINKS_GITHUB_TOKEN` | 同左 | — | 可选：读取 GitHub 仓库 About 用的令牌，把 API 限额从 60 次/小时提升到 5000 次/小时 |

---

## 四、部署方式

### 4.1 Linux 二进制 + systemd（推荐单机）

```bash
# 1) 交叉编译（在开发机执行；产物是 Linux 静态二进制，约 21MB，目标机不需要装 Go）
bash deploy/go/build-linux.sh              # amd64
bash deploy/go/build-linux.sh arm64        # ARM 服务器

# 2) 服务用户与目录（SQLite 要写 data/，不能用 nobody）
sudo useradd -r -s /usr/sbin/nologin durlinks 2>/dev/null || true
sudo mkdir -p /opt/durlinks/app /opt/durlinks/data
sudo install -m 0755 dist/durlinks-server-linux-amd64 /opt/durlinks/app/durlinks-server
sudo chown -R durlinks:durlinks /opt/durlinks

# 3) 配置：放二进制同目录，程序启动时自动读 appsettings.json
sudo tee /opt/durlinks/app/appsettings.json >/dev/null <<'EOF'
{
  "Database": { "Provider": "sqlite", "Path": "/opt/durlinks/data/durlinks.db" },
  "Kestrel": { "Host": "localhost" },
  "Ports": { "Public": 8789, "Admin": 8788 },
  "Web": { "Mode": "go", "AdminMode": "go" },
  "Security": { "BehindProxy": true },
  "Jwt": { "Secret": "换成 openssl rand -base64 48 的输出" }
}
EOF
sudo chown durlinks:durlinks /opt/durlinks/app/appsettings.json
sudo chmod 600 /opt/durlinks/app/appsettings.json

# 4) systemd（单元文件仓库里现成的：deploy/durlinks.service）
sudo cp deploy/durlinks.service /etc/systemd/system/durlinks.service
sudo systemctl daemon-reload
sudo systemctl enable --now durlinks
sudo systemctl status durlinks --no-pager
```

要点：

- **JWT 密钥必须 ≥32 位**，否则生产模式直接拒绝启动（含 `CHANGE_ME`、`dev-` 占位符也会被拒）；只做本地调试可设 `DURLINKS_ENV=development`。
- 用 PostgreSQL：`Database.Provider` 改 `postgres`，再加 `"ConnectionStrings": { "Postgres": "Host=...;Port=5432;Database=durlinks;Username=durlinks;Password=CHANGE_ME" }`；也可以完全走环境变量（见 4.4）。
- 不想用配置文件，就在 unit 里加 `EnvironmentFile=/etc/durlinks/durlinks.env`，键值统一用 `DURLINKS_*`。
- **导入模板已内置进二进制**，不用再往服务器拷 xlsx；要自定义就放 `/opt/durlinks/app/templates/导入模板.xlsx` 覆盖。
- 升级 = 换 `/opt/durlinks/app/durlinks-server` + `sudo systemctl restart durlinks`；数据始终在 `/opt/durlinks/data/`。
- 本项目是 **durlinks-demo**：测试实例跑在 `durlinks-demo.service`、目录 `/opt/durlinks-demo`。上面这套 `durlinks` 用户 / `durlinks.service` / `/opt/durlinks` 属于**同机另一个项目**，不要重启或覆盖（见 `docs/DEPLOY-TEST.md` 的「Naming」一节）。

日常增量更新（交叉编译 → SFTP 推送 → sha256 校验 → 原子替换 → 重启 → 探活 → 失败自动回滚）用一条命令，详见 `docs/DEPLOY-TEST.md`：

```bash
bash deploy/go/build-linux.sh amd64 && python deploy/go/remote_deploy.py \
  --binary dist/durlinks-server-linux-amd64 --service durlinks-demo \
  --remote-dir /opt/durlinks-demo --health http://127.0.0.1:8789/
```

（凭据从根目录 `secrets.env` 读取，不入库；Git Bash 下路径参数前加 `MSYS_NO_PATHCONV=1`。）
`secrets.env` 含 `SERVER_HOST` / `SERVER_SSH_PORT` / `SERVER_USER` / `SERVER_PASSWORD`，且必须带
SSH 信任锚：`SERVER_HOST_KEY_SHA256=SHA256:<base64>`（固定主机密钥指纹），或服务器在
`known_hosts` 中的条目（路径可用 `SERVER_KNOWN_HOSTS` 指定）。两者皆无时部署脚本拒绝连接，
不做静默首次信任。来源优先级为命令行参数 > env 文件 > 进程环境，env 文件为准、残留的
shell 环境值不得覆盖；命令行 `--password` 一律拒绝。详见 `docs/DEPLOY-TEST.md`。

防火墙只放行反代机器；直接暴露时放行 8789/8788，但**管理端 8788 不要裸露公网**。

### 4.2 Windows 一键启动

`deploy/windows/` 下脚本已处理 GBK 编码与端口占用（重复启动不会报「绑定端口失败」）：

```
deploy\windows\start.bat             :: 前台启动，Ctrl+C 停止
deploy\windows\start-background.bat  :: 后台启动
deploy\windows\stop.bat              :: 停止
```

工作方式：构建 `run/durlinks-server.exe` → 双击 `start.bat` → 访问 <http://localhost:8788>。
脚本会检查 8788/8789 是否已被本项目占用；被别的程序占用会拒绝启动，`-force` 只结束本项目的进程。

### 4.3 Docker Compose

仓库自带 Go 版 Dockerfile（`deploy/Dockerfile`，多阶段构建，最终镜像只有单个二进制 + CA 证书）。两套 Compose 都**在仓库根目录执行**（构建上下文是仓库根）；Go 服务端直接渲染两个端口，不需要 nginx / 静态站容器。

**SQLite 单机版**（`deploy/docker-compose.yml`，服务名 `durlinks`，自带 build）：

```bash
# JWT 密钥必须 ≥32 位；占位符会被服务端拒绝启动
JWT_SECRET="$(openssl rand -base64 48)" \
  docker compose -f deploy/docker-compose.yml up -d --build
```

- 端口 `8789` / `8788` 直接绑定宿主机全部网卡——**管理端 8788 不要裸露公网**，公网部署请改走下面的生产版 + 反代，或自行把端口映射改成 `127.0.0.1:8788:8788`。
- 数据在宿主机仓库根的 `data/`（卷 `../data:/app/data`，相对 `deploy/`），数据库与初始口令文件都在里面。
- 初始管理员 `admin` 的口令：首次启动随机生成，写在宿主机 `data/admin-initial-password.txt`（**不进容器日志**）；想预设口令，在 compose 的 `environment:` 里加一行 `DURLINKS_ADMIN_PASSWORD: "你的强口令"`（只在首次建库时生效，宿主机 shell 里 export 不会透传进容器）。

**PostgreSQL 生产版**（`deploy/docker-compose.prod.yml`，服务名 `db` + `api`）：注意它用现成镜像 `durlinks-demo:latest`、**不带 build**，必须先手动构建镜像，再配 `.env`，顺序不能反：

```bash
# 1) 先构建镜像（在仓库根目录）
docker build -f deploy/Dockerfile -t durlinks-demo:latest .

# 2) 配环境变量：改 PG_PASSWORD 与 JWT_SECRET（≥32 位），可选 PG_DATABASE / PG_USER / API_IMAGE
cp deploy/.env.example deploy/.env
# 编辑 deploy/.env

# 3) 启动（.env 从 deploy/ 下读取）
docker compose -f deploy/docker-compose.prod.yml up -d
```

- 端口只绑 `127.0.0.1:8789` / `127.0.0.1:8788`，**必须前置反向代理**（nginx / Caddy / Lucky，见 4.5）；compose 已预置 `DURLINKS_BEHIND_PROXY=true` 与 `DURLINKS_COOKIE_SECURE=true`，反代需覆盖 `X-Real-IP` / `X-Forwarded-For`。
- 数据：PostgreSQL 在命名卷 `pgdata`；应用 `data/` 在宿主机 `deploy/data/`（卷 `./data:/app/data`，相对 `deploy/`），与 SQLite 版的仓库根 `data/` 不是同一个目录，别混。
- 初始管理员 `admin` 的口令：首次启动随机生成，写在宿主机 `deploy/data/admin-initial-password.txt`（**不进容器日志**）；想预设口令就在 `deploy/.env` 里填 `ADMIN_PASSWORD`（只在首次建库时生效；建库后改它不会改已有口令，改密走管理端）。

**升级**（数据都在卷里，换镜像不丢数据）：

```bash
git pull
# SQLite 版：重新构建并起（JWT_SECRET 沿用原来的）
JWT_SECRET="沿用原来的密钥" docker compose -f deploy/docker-compose.yml up -d --build
# 生产版：重建镜像后 up（deploy/.env 不用动）
docker build -f deploy/Dockerfile -t durlinks-demo:latest .
docker compose -f deploy/docker-compose.prod.yml up -d
```

JWT 密钥升级前后必须保持一致，换了密钥所有登录令牌失效（需重新登录，数据不受影响）。

**备份**：

```bash
# SQLite 版：停服后拷数据库文件（或直接拷整个 data/）
docker compose -f deploy/docker-compose.yml stop
cp data/durlinks.db /backup/durlinks-$(date +%F).db
docker compose -f deploy/docker-compose.yml start

# 生产版：pg_dump 导出（PG_USER / PG_DATABASE 以 deploy/.env 为准，默认 durlinks_demo）
docker compose -f deploy/docker-compose.prod.yml exec db \
  pg_dump -U durlinks_demo -Fc durlinks_demo > durlinks-$(date +%F).dump
# 恢复：cat durlinks-YYYY-MM-DD.dump | docker compose -f deploy/docker-compose.prod.yml exec -T db \
#   pg_restore -U durlinks_demo -d durlinks_demo --clean
```

环境变量方式与 4.4 相同。

### 4.4 纯环境变量启动（容器 / 无配置文件场景）

```bash
DURLINKS_DB_PROVIDER=postgres \
DURLINKS_POSTGRES="Host=db;Port=5432;Database=durlinks;Username=durlinks;Password=CHANGE_ME" \
DURLINKS_HOST=0.0.0.0 \
DURLINKS_JWT_SECRET="至少32位随机串" \
./durlinks-server
```

SQLite 场景更简单，什么都不设，二进制同目录放个 `data/` 就能跑。

### 4.5 反向代理与 HTTPS

两个域名分别指向两个端口：

```nginx
server {
    listen 443 ssl http2;
    server_name links.example.com;
    location / {
        proxy_pass http://127.0.0.1:8789;
        proxy_set_header Host $host;
        # 投稿限流与「IP 提交排行」靠这两个头取真实 IP：
        # 必须用 $remote_addr 覆盖，不能写成 $proxy_add_x_forwarded_for（那样客户端能自己伪造）
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $remote_addr;
    }
}
server {
    listen 443 ssl http2;
    server_name links-admin.example.com;
    location / {
        proxy_pass http://127.0.0.1:8788;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $remote_addr;
    }
}
```

- 单域名：`/` 转 8789，`/console/` 转 8788
- Caddy：`links.example.com { reverse_proxy 127.0.0.1:8789 }`（默认已带 `X-Forwarded-For`）
- 反代场景必须打开 `Security:BehindProxy=true`（同时保持 `Kestrel:Host=localhost`，只让反代能连到应用）；不打开则服务端不信任代理头，投稿 IP 会记成 `127.0.0.1`，每 IP 限流失效
- **真实 IP 前提**：服务端只在 `RemoteAddr` 是回环 / 内网地址时才信 `X-Real-IP`、`X-Forwarded-For` 首段，并要求反代**覆盖**这两个头。若反代只是追加（`$proxy_add_x_forwarded_for`），投稿者可以自己塞一个假 IP 绕过「每 IP 每小时 10 批」。

---

## 五、数据库

- **SQLite（默认）**：零依赖，备份就是拷 `durlinks.db`
- **PostgreSQL（多人）**：`Database:Provider=postgres` + `ConnectionStrings:Postgres`

初始化 PostgreSQL：

```sql
CREATE USER durlinks WITH PASSWORD '换成强口令';
CREATE DATABASE durlinks OWNER durlinks;
```

切换后端不会自动搬数据；用管理端「导出数据包 / 导出 Excel」迁移。表结构由服务端幂等升级。

---

## 六、备份 / 恢复

Go 单二进制部署没有独立的静态站目录，备份很简单：

```bash
# SQLite：停服后直接拷数据库文件
cp /opt/durlinks/data/durlinks.db /backup/durlinks-$(date +%F).db

# PostgreSQL：pg_dump
pg_dump -U durlinks -Fc durlinks > durlinks-$(date +%F).dump

# 连同运行配置一起留存
cp /opt/durlinks/app/appsettings.json /backup/
```

恢复时反向操作：放回数据库文件 / `pg_restore` 导入，再把 `appsettings.json` 放回程序目录，重启服务。

跨机器换系统时用管理端「导出数据包」拿到 zip（含链接、发布库、统计），在新机导入即可。数据库配置详见 `docs/DATABASE.md`。

数据包与待审核投稿：未隐藏发布库中的待审核投稿会随包导出（条数明示在包内 README.txt 与 stats.json 的 `pendingSubmissions`），恢复导入后将直接发布、不再经过审核，恢复前请先确认内容；全站隐藏库中的待审核投稿不随包导出（`siteHiddenPendingSubmissions`）。`libraries.json` 校验失败时不再整包拒绝：跳过新建发布库并给出警告，链接照常恢复到所选发布库；单条超限链接行同样跳过并在报告中计数。

---

## 七、Excel 导入

模板：管理端「导入 Excel」弹窗里的 **↓ 下载导入模板** 直接下载（模板已内置进二进制，部署时不用再额外带文件；要自定义就放 `templates/导入模板.xlsx` 覆盖）。

模板 14 列：序号 / 链接形式 / 分类 / 名称 / 链接 / 提取码 / 网盘过期时间 / 平台 / 版本 / 附属链接 / 标签 / 备注 / AI摘要 / 记忆点（导入按列名识别，列序可调）。普通 Excel 导出为 14 列（序号 / 链接形式 / 分类 / 名称 / 链接 / 附属链接 / 提取码 / 网盘过期时间 / 平台 / 版本 / 备注 / AI摘要 / 标签 / 添加时间，不含记忆点与人工可用标记）；数据包导出在其后多记忆点、人工可用（标记时间）、人工标记人三列，共 17 列。

- 序号、AI摘要自动生成，不用填
- 记忆点是仅管理员可见的内部备注（≤500 字，列名也认「记忆点/内部备注」）：导入可填，普通 Excel 导出不含，只有数据包包含；旧模板无此列照常导入
- 人工可用/人工标记人是数据包列：导入识别「人工可用」列（标记时间，或手填「是」按导入时间标记）恢复标记与检测可用状态；旧数据包无此列照常导入（无标记），同 URL 精确重复跳过时不触碰既有行的标记
- 添加时间不再出现在模板里：新建或导入时由服务端写入入库时间
- 只有「网盘」才填提取码与过期时间
- 「下载直链」必填平台
- 大文件（数万行）后台导入，关掉弹窗进度也不丢

---

## 八、安全清单（部署后务必做）

1. 登录管理端，**立刻修改 admin 密码**（系统设置 → 修改密码），并删除 `data/admin-initial-password.txt`
2. 换掉 `Jwt:Secret`，不要用示例值
3. 数据库使用强口令，且只监听本机/内网
4. 管理端口 8788 不要直接暴露公网；必须暴露时加反代鉴权或 IP 白名单
5. 建议给 admin 开启 MFA（系统设置 → 两步验证）
6. `secrets.env`、`appsettings.json`、数据库文件不要提交到 Git
7. 投稿限流依赖真实 IP：反代必须**覆盖** `X-Real-IP` / `X-Forwarded-For`（见 4.5），否则限流形同虚设
8. 通知里的钉钉 webhook、SMTP 密码存库为明文，备份文件请当敏感数据处理；界面只会回显 `********`

---

## 九、常见问题

**绑定端口失败**：程序已在运行，或有别的程序占了 8788/8789。Windows 用 `deploy/windows/stop.bat` 停掉，或 `start.bat -force` 只结束本项目进程。

**改了 CSS/JS 没生效**：前端资源是 `go:embed` 编进二进制的，必须重新编译（`bash deploy/go/build-local.sh`）并重启进程，光改源文件没用。

**管理端能登录但接口 401**：令牌失效或前后端版本不匹配，重新登录；仍是 401 则重新编译部署。

**登录页白屏**：不要再用旧静态站目录，服务端直接渲染模式下用户端/管理端由 Go 生成。

**导入报时间格式错误**：新版本已修复（Excel 时间按 +08:00 转 UTC），旧库请重新导入。

---

## 十、开发与发布

```bash
cd src/Durlinks.GoServer
go vet ./...                          # 静态检查
go build -trimpath -ldflags "-s -w" . # 本地编译
bash ../../deploy/go/build-local.sh   # 完整本地构建 + 部署到 run/
```

版本记录见 `docs/VERSION.md`。提交前确认 `git status` 里没有 `secrets.env`、数据库、书签导出表、`.workbuddy/` 记忆目录。

## 许可证

本项目采用 [Apache License 2.0](LICENSE) 开源。DurLinks / DurLinks-demo 名称与品牌图标不在本许可证授权范围内，见许可证第 6 条（商标）。
