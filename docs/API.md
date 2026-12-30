# DurLinks-demo API 接口文档

> 依据源码 `src/Durlinks.GoServer/main.go` 的路由注册逐条梳理，共 **159 个 API 路由**（另有 `/rss.xml`、`/s/{code}` 两个非 `/api` 公开资源，以及管理端口的 `/api/admin/` 兜底）。应用版本 `1.9.1`（`AppVersion`），本文包含该版本之后已合入源码、尚未发版的接口变更。
>
> 接口目前**没有版本号前缀**（无 `/api/v1`）、没有 OpenAPI 描述文件，本文即当前契约。后续客户端接入的缺口与建议见第 11 节。

## 1. 概览

### 1.1 双端口模型（最重要，先看这里）

服务是两个独立的 HTTP 服务，接口按端口严格隔离，客户端通常需要配置**两个 base URL**（或由反向代理按路径分流到两个端口）：

| 端口 | 默认值 | 配置名 | 环境变量 | 用途 |
|---|---|---|---|---|
| 公开端口（public） | 8789 | `ports.public` | `DURLINKS_PORT_PUBLIC` | 公开只读站 + 4 个公开写接口 |
| 管理端口（admin） | 8788 | `ports.admin` | `DURLINKS_PORT_ADMIN` | 登录/验证码/MFA + 全部管理接口 |

- 监听地址配置 `kestrel.host`（env `DURLINKS_HOST`，默认 `localhost`）：仅当值为 `0.0.0.0` 时绑全部网卡，否则一律绑 `127.0.0.1`。即默认只监听回环，公网暴露靠反向代理/隧道，**客户端应以部署方给出的 base URL 为准，不要写死端口**。
- 服务本身是明文 HTTP，TLS 由反向代理终结。超时：请求头 15s、读体公开 60s/管理 120s、写 300s、空闲 120s，请求头上限 1MiB。
- 路由可见性（易踩坑）：

| 接口组 | 公开端口 | 管理端口 |
|---|---|---|
| `GET /api/links`、`/api/filters`、`/api/libraries` | 匿名可用 | 已注册，但需登录 |
| `GET /api/me`（token 查用户信息） | 带 Bearer token 可用 | 未注册（用 `/api/auth/me`） |
| `GET /api/site-info`、`GET /api/version`（客户端启动探针） | 匿名可用（维护模式亦可用） | 未注册 |
| `POST /api/submit`、`/api/share-box`、`/api/feedback`、`POST /api/links/{id}/click` | 匿名可用 | 未注册（登录后 404） |
| 验证码、登录、MFA 登录、MFA 状态查询 | 403 纯文本 | 匿名可用 |
| 登出、当前账号、改密、MFA 绑定/关闭 | 403 纯文本 | 需登录 |
| 全部 `/api/admin/*`、`/api/auth/users*` | 403 纯文本 | 需登录（部分需超级管理员） |
| `GET /rss.xml`、`GET /s/{code}` | 匿名可用 | 未注册，404 |

即：**认证只能走管理端口，公开数据与投稿只能走公开端口**。公开端口的守卫（`portGuard`）只放行公开搜索的 GET（`/api/links`、`/api/filters`、`/api/libraries` 前缀）和上述 4 个写接口，其余 `/api/*`（`GET /api/me`、`/api/site-info`、`/api/version` 三条精确路径除外）一律返回 `403` 纯文本「只读端口：仅允许公开搜索的 GET 请求」（非 JSON，与是否带令牌无关）。

### 1.2 接口分级（稳定性预期）

| 级别 | 范围 | 说明 |
|---|---|---|
| 公开接口 | 第 4 节 + RSS/分享页 | 面向访客与只读客户端，变更应保持兼容 |
| 认证接口 | 第 5 节 | 客户端登录必需；验证码+MFA 流程是当前唯一登录方式 |
| 管理接口（Admin） | 第 6–9 节大部分 | 普通管理员与超级管理员均可调用；原为管理控制台内部接口，字段可能随 UI 演进 |
| 超级管理员接口（SuperAdmin） | 用户管理、审计、通知、备份、数据包、LLM 配置、站点信息写入、主题全站设置、OPML/补料导出等 | 普通管理员调用返回 403 |
| Legacy 接口 | `GET/PUT /api/admin/llm/config`、`DELETE /api/admin/libraries/{id}`（恒 400） | 兼容保留，新客户端不要用 |

### 1.3 角色

两种角色，JSON/JWT 中为字符串：`"SuperAdmin"`（超级管理员）、`"Admin"`（普通管理员）。角色以数据库当前值为准，每次请求回查，降权/禁用/改密立即生效。

## 2. 通用约定

### 2.1 鉴权

- 管理端口除白名单（`/api/auth/login`、`/api/auth/mfa/login`、`/api/auth/captcha`、`/api/auth/captcha/image`、`/api/auth/mfa/check`）外，`/api/*` 必须带凭证：`Authorization: Bearer <token>`（`bearer` 前缀大小写不敏感），凭证可以是登录 JWT，也可以是 API Token（见下条与 5.3）。
- 仅 GET/HEAD 可用登录 Cookie `durlinks_token` 代替 Bearer（为下载直链设计）；**写操作必须用 Bearer**。Cookie 只认 JWT，API Token 塞进 Cookie 不受理。原生客户端应统一用 Bearer，不要依赖 Cookie。
- JWT 为 HS256，有效期 **12 小时**，无刷新接口；过期只能重新登录（含验证码/MFA）。登出、改密、MFA 开关、角色变更、禁用都会使该账号**全部已发 JWT 立即失效**（TokenVersion 机制），无单设备会话概念。此条只针对 JWT，API Token 的失效规则见下条，两者不同。
- **API Token**（原生客户端，见 5.3）：管理员在控制台「个人设置」创建，明文形如 `dl_...`，仅创建时显示一次，服务端只存 SHA-256 哈希。带 `Authorization: Bearer dl_...` 调管理接口，权限跟随所属账号角色（普通管理员 token 不能用超管接口）；创建时可选只读（`read`，仅 GET/HEAD，写操作 403，且不能导出/下载数据）或可写（`write`），有效期自选（含长期，最长 10 年），每账号最多 50 个。失效规则：token 过期/被吊销立即失效；**超管重置该账号密码、禁用该账号、或删除该账号时，其全部 API Token 被连带吊销**（禁用后再启用不复活）；本人改密、登出、MFA 开关、角色变更不影响 token（角色变更后权限按新角色）。Token 不能管理 Token、不能改密/操作 MFA/登出、不能做用户管理写操作、不能访问整库备份/恢复接口（`/api/admin/data/*` 全方法）、不能改通知配置或发测试通知（`PUT /api/admin/notify`、两个 notify test 接口），以上一律 403、只认登录会话；删库、数据包等敏感操作的密码二次确认保持不变。
- 未登录/令牌无效/账号状态变化 → `401 {"message": "..."}`（文案分别为「未登录」「登录已过期，请重新登录」「登录状态已失效，请重新登录」）；普通管理员调用超级管理员接口 → `403 {"message":"需要超级管理员权限"}`。

### 2.2 响应与错误格式

- **无信封**：成功直接返回业务对象/数组，状态码基本恒为 `200`（创建也不用 201；例外：点击信标 204、删除分类 204）。`Content-Type: application/json; charset=utf-8`。
- 错误统一：`{"message": "中文文案"}`，个别接口带机器码 `code`（投稿 `invalid_url`、建链冲突 `auto_hidden_exists`、MFA 挑战失效 `challenge_dead`），MFA 第二步错码带 `attemptsLeft`。**`message` 是人读文案、不是稳定错误码**，客户端应以 HTTP 状态码分类、message 仅展示。
- 500 多为固定文案「服务器内部错误」（真实错误只进服务端日志）；少数接口回原始错误文本（备份创建/恢复、坏 JSON 等，见各节）。
- 非 JSON 例外：公开端口守卫 403 纯文本；未匹配路径 404、方法不符 405 为纯文本（见 2.7）；维护模式下 RSS/分享页为 503 HTML。客户端解析 JSON 前应先看状态码与 Content-Type。
- 下载类接口返回文件流（xlsx/zip/csv/opml/备份），见各节。

### 2.3 请求体

- JSON 解析宽容：未知字段忽略（传错字段名不报错、只是不生效）、字段名大小写不敏感、空 body 按零值处理（由各接口必填校验决定）。坏 JSON/类型错误/超限 → `400`（超限文案「请求体过大」，不用 413）。
- 请求体上限逐接口不同（8KiB–16MiB，见各节）；未特别标注的 JSON 接口多为 1MiB。上传类为 `multipart/form-data`，文件字段名统一 `file`。
- `Content-Type` 基本不校验，**例外**：公开写接口 `submit`/`share-box`/`feedback` 强制以 `application/json` 开头，否则 `415`。客户端仍应规范发送 `application/json`。

### 2.4 分页、时间、ID、枚举

- 分页参数 `page`（默认 1）/`pageSize`（默认 20），非法值静默回退默认，超末页自动钳到末页（响应中的 `page` 为实际页）。列表响应多为 `{items, total, page, pageSize, totalPages}`；少数接口无 `totalPages`（反馈、投稿批次）或结构不同，见各节。`pageSize` 上限逐接口不同（100–1000）。
- 时间字段统一 UTC 毫秒 ISO8601：`2026-12-20T07:44:38.000Z`。例外：投稿批次/IP 统计时间为本地时区短格式 `MM-DD HH:mm`；审计 CSV 与筛选日期按 UTC+8；OPML 时间为 RFC1123Z；`expireAt` 是自由文本、不是日期类型。
- ID 为整数（JSON number），路径 id 须正整数；无 UUID。投稿编号 `code` 形如 `S202612030042`。
- 枚举：
  - 检测状态 `checkStatus`：`""` 未检测、`ok` 有效、`broken` 失效、`blocked` 受限、`warn` 异常、`unreachable` 无法访问、`timeout` 超时、`unsupported` 不支持。失败集 = broken/blocked/warn/unreachable/timeout。
  - 导入来源 `importSource`：`0` 人工导入、`1` AI 接入、`2` 投稿。
  - 投稿状态 `submissionState`：`0` 普通、`1` 待审核、`2` 已通过、`3` 已拒绝。
  - 渠道 `channel`：`web`（默认）/`client`，决定发布库可见性口径。

### 2.5 语言

公开接口的错误文案与 `checkStatusLabel` 按语言本地化（`zh-CN`/`en`/`zh-TW`）：Cookie `durlinks_lang` > `Accept-Language` 请求头 > 站点默认语言。客户端传 `Accept-Language` 即可。管理接口文案为中文。

### 2.6 维护模式与功能开关

超级管理员可开启维护模式（前台管控）：公开读接口与投稿/分享/反馈返回 `503` JSON（不带 `Retry-After`），点击信标静默 204 不计数，RSS/分享页返回 503 HTML（带 `Retry-After: 3600`）；管理端口不受影响。**例外**：`GET /api/site-info` 与 `GET /api/version` 维护模式下仍返回 200，客户端靠 `site-info.maintenance` 显示维护提示、靠 `version` 区分「维护中」与「地址填错」。投稿、收纳箱、反馈、RSS、精选/热门 Tab 各有开关，关闭时分别返回 403/403/403/404 或参数被忽略（见各节）。客户端应友好提示，不要重试风暴。

### 2.7 未匹配路径行为

管理端口先鉴权后路由：未登录访问任意 `/api*`（含不存在路径）先得 401；已登录后，未匹配的 `/api/admin/*`（任意方法，含已注册路径加尾斜杠、用错方法）→ `501 {"message":"该接口在 Go 版服务端尚未实现：<METHOD> <path>"}`；已注册非 admin 路径用错方法 → `405` 纯文本；其余未匹配 → `404` 纯文本。公开端口未知 API 普遍 403 而非 404（见 1.1）。**客户端不能只看状态码猜端口/路径问题。**

### 2.8 CORS、缓存、限流

- **无 CORS**：无 `Access-Control-*` 响应头、无 OPTIONS 预检处理。浏览器跨源直连不可行，需同源部署或反向代理转发；原生/服务端客户端不受影响。
- JSON API 无 ETag、无 Cache-Control，不支持条件请求。ETag 仅 RSS 与品牌图标；下载类带 `Cache-Control: no-store`。
- 限流为进程内内存实现（重启清零），按真实 IP 计：默认用连接对端 IP；仅当 `security.behindProxy=true` 且对端为回环或 `security.trustedProxies`（IP/CIDR）时采信 `CF-Connecting-IP` > `X-Real-IP` > `X-Forwarded-For` 首段。限流拒绝统一 `429` JSON，普遍不带 `Retry-After`（投稿/反馈小时限额除外）。公开读接口无限流；各写接口限流见各节。

## 3. 客户端接入指南

原生客户端双模式（2026-12-20 定版）：**未填写 token 时只接前端公开接口**（3.1/3.2，走公开地址）；**填写有效 token 后显示管理端部分**（3.3，走管理地址），并可切换回前端模式。客户端需配置公开、管理两个地址。填入 token 后先调公开端口 `GET /api/me` 验证并拿到用户名/角色/权限范围，决定显示哪些管理入口；返回 401 则保持前端模式。

### 3.1 前端模式（浏览/搜索，无需 token）

启动先探针：`GET {public}/api/version` 确认是 DurLinks-demo 服务端并做兼容判断，`GET {public}/api/site-info` 取站名/Logo/公告/开关/维护状态（见 4.10/4.11，维护模式亦可用）。

浏览走公开端口，三件套（注意 `channel=client`，与 web 渠道可见库不同）：

```text
GET {public}/api/libraries?channel=client
GET {public}/api/filters?channel=client
GET {public}/api/links?channel=client&page=1&pageSize=50&libraryId=1&q=关键词
```

- 分页拉取用 `totalPages` 判断结束；`pageSize` 上限 1000。
- 精选 `featured=1`、热门 `hot=1|week` 为跨库榜单；Tab 被管理员关闭时自动回退普通列表，客户端不要假设一定生效。
- 公开 DTO 中点击量、探测详情、内部备注恒为零值，不要据此做 UI；可用性只看 `checkStatus`/`checkStatusLabel`。
- 当前没有增量同步接口（无 `updatedSince`/游标）：客户端只能全量分页拉取后本地比对，或用 RSS 最新源（50 条）做新条目提示。见第 11 节建议。

### 3.2 投稿 / 反馈 / 分享（匿名写）

走公开端口：`POST /api/submit`（投稿，进待审核）、`POST /api/feedback`、`POST /api/share-box`（铸分享码，返回相对路径 `/s/{code}`，分享内容无 JSON 读取接口，只能打开 HTML 页）强制 `Content-Type: application/json`；`POST /api/links/{id}/click?channel=client`（点击信标，带 `channel=client` 按 client 渠道可见性计数，不带按 web）无请求体、不校验 Content-Type。

### 3.3 管理模式（填写 API Token 后）

走管理端口，请求带 `Authorization: Bearer dl_...`（token 在管理控制台「个人设置 → API Token」创建，见 5.3）。只读 token 只能 GET，写操作返回 403，且导出/下载类 GET（审计导出、OPML、补料 Excel）同样 403；整库备份/恢复（`/api/admin/data/*`）、通知配置写入与测试通知对任何 token 一律 403，只认登录会话，客户端不要提供这些入口。权限跟随账号角色，客户端应按 `GET /api/me` 返回的 `capabilities` 隐藏无权入口。敏感操作（删库、数据包导入导出等）仍需输入账号密码二次确认，客户端需弹密码框。

不用 token、直接账密登录也可以（JWT，12 小时），登录必须先取验证码（JSON 形式最适合客户端）：

```text
GET  {admin}/api/auth/captcha                      → {id, svg, imageUrl}
POST {admin}/api/auth/login  {username, password, captchaId, captchaCode}
  ├─ 未开 MFA → {token, username, role, mfaEnabled, mfaRequired:false}
  ├─ 开 MFA 未带 totpCode → {mfaRequired:true, mfaToken}，再 POST /api/auth/mfa/login {mfaToken, code}
  └─ 开 MFA 带 totpCode → 一步登录直接发 token
之后所有请求带 Authorization: Bearer <token>（12 小时有效，无刷新）
```

- 验证码 4 字符、5 分钟有效、**单次使用**（答错也作废，必须重新获取）。
- MFA 挑战 5 分钟有效、最多试 5 次；返回 `code:"challenge_dead"` 时回登录第一步重走。
- 收到 401 即凭证失效（JWT 过期/改密/禁用，或 token 过期/被吊销/账号被禁用删除/被超管重置密码），清本地凭证并回前端模式或引导重新登录；403 为权限不足（普通管理员调用超级管理员功能，或只读 token 写操作），客户端应按 `role`/`capabilities` 隐藏相应入口。
- 异步任务（识别任务、检测任务、Excel 大文件导入、补图标、批量补料）无推送，靠轮询状态接口；官方前端轮询间隔 1–2.5 秒，客户端建议不短于 1 秒、任务结束即停。
- 下载类（模板、导出、审计 CSV）是 GET，可用 Bearer 拉流；**只读 token 除空白导入模板外不能下载/导出**（403），需导出请用可写 token 或登录会话；整库备份下载对任何 token 都 403，只认登录会话。数据包导出/导入是 POST 且需当前密码二次确认，UI 需密码输入框。
- 写操作普遍**不幂等**（重复提交可能重复创建/重复计数），无幂等键机制；网络超时后不要盲目重试写请求，先查询确认结果。

### 3.4 示例

```bash
# 只读：客户端渠道链接列表
curl '{public}/api/links?channel=client&page=1&pageSize=20'

# 登录：先取验证码（svg 展示给用户填写），再登录
curl '{admin}/api/auth/captcha'
curl -X POST '{admin}/api/auth/login' -H 'Content-Type: application/json' \
  -d '{"username":"<user>","password":"<password>","captchaId":"<id>","captchaCode":"<code>"}'

# 管理：带 API Token 查链接（只读 token 亦可）
curl '{admin}/api/admin/links?page=1&pageSize=20' -H 'Authorization: Bearer dl_<token>'

# 填入 token 后先验证并查用户信息（公开端口）
curl '{public}/api/me' -H 'Authorization: Bearer dl_<token>'
```

## 4. 公开接口（公开端口，匿名）

### 4.1 GET /api/links — 公开链接列表

可见性：未隐藏、未删除、非待审核，且所属发布库未删除、非全站隐藏、当前渠道可见。维护模式 503。

Query 参数（全部可选；非法整数静默回退默认）：

| 参数 | 类型/默认 | 说明 |
|---|---|---|
| `page` / `pageSize` | int / 1、20 | `pageSize` 钳制 1–1000；超末页钳到末页。前台管控的「每页条数」不影响 API 默认值 |
| `channel` | string / web | 仅 `client` 切客户端渠道，其余任何值按 web |
| `q` | string | 关键词：空白分词（最多前 16 词），词间 AND、字段间 OR；匹配标题/URL/分组/摘要/平台/附属 URL/子链接，大小写不敏感 |
| `group`/`groups`、`tag`/`tags`、`platform`/`platforms` | string/多值 | 原子/精确匹配；多值支持重复参数或逗号分隔、值间 OR；复数参数非空时忽略单数 |
| `linkType` | string | 精确相等 |
| `libraryId` | int | 仅 >0 生效；不存在的库返回空列表不报错；精选/热门模式下被强制清除（跨库） |
| `featured` | string | 仅 `=1` 生效：只看精选，手动序→星标时间倒序；精选 Tab 关闭时忽略 |
| `hot` | string | `=1` 累计点击热门（仅点击>0）；`=week` 近 7 天（Asia/Shanghai 日期含今天）；热门 Tab 关闭时忽略；与 featured 互斥、featured 优先 |
| `sort` | string / 站点默认（默认 `latest`） | `latest` 收录倒序 / `hot` 累计点击倒序（含零点击）/ `featured` 星标置顶；非法忽略；`hot/featured` 受对应 Tab 开关门控；精选/热门模式下不生效 |
| `importSource` / `importSources` | int 枚举 0/1/2 | 非法值 → `400`（本接口唯一参数校验错误）；复数非空时优先 |
| `checkStatus` | string | 精确状态值，或哨兵 `failed`（五种失败合集）、`unprobed`（未检测）；未知值忽略 |

响应 `200 {items: LinkDto[], total, page, pageSize, totalPages}`；`total=0` 时 `items=[]`、`totalPages=0`、`page=1`。

`LinkDto` 公开字段：`id, sortOrder, linkType, groupName, title, url, iconUrl`（空串=无图标）`, urls[]`（附属 URL）`, extractCode, expireAt, platform, version, remark, summary`（均可 null）`, createdAt, importSource, importSourceLabel`（固定中文，不随语言变）`, subLinks[{url, title|null}], tags[], isHidden, isDeleted`（恒 false）`, isStarred, starredAt, submissionState, libraryId, libraryName, libraryVisible`（该库的 **web** 可见性，client 渠道下可能为 false）`, checkStatus, checkStatusLabel`（按请求语言本地化）。

以下字段存在但公开侧**恒为零值**，不要依赖：`memoryPoint, starredSort, clickCount, lastClickedAt, clicks7d, autoHiddenAt, checkFailStreak, checkSource, checkHttp, checkError, checkLatency, checkedAt, manualOkAt, manualOkBy, contentChangedAt, contentChangeReason`。即探测详情与点击量不公开，仅 `checkStatus` 公开。

### 4.2 GET /api/filters — 筛选项词表

Query：`channel`（同 4.1）。响应 `200 {groups: string[], tags: string[], platforms: string[]}`，取自当前渠道可见链接实际出现的分组/标签/平台，去重、字典序，空集为 `[]`。维护模式 503。

### 4.3 GET /api/libraries — 公开发布库列表

Query：`channel`（同 4.1）。响应 `200 LibraryDto[]`：`{id, name, description|null, visibleOnWeb, visibleOnClient, isSiteHidden, sortOrder, linkCount, createdAt}`，按 `sortOrder, id` 排序，仅当前渠道可见且非全站隐藏的库。注意公开侧 `linkCount` 恒为 0、`isSiteHidden` 恒为 false。投稿选库以本接口 web 渠道结果为准。维护模式 503。

### 4.4 POST /api/submit — 访客投稿

前置：维护 503；投稿开关关 403；Content-Type 非 JSON 415；请求体上限 256KiB。

请求体：

```jsonc
{
  "libraryId": 1,        // int|null 可选；缺省用第一个 web 可见库；指定但非 web 可见 → 400
  "items": [ /* 1–10 条 */ ]
  // "website" 为蜜罐字段，客户端不要传
}
```

`items[]` 字段（长度按 Unicode 字符数，超限整批 400 并注明行号）：

| 字段 | 必填 | 校验/处理 |
|---|---|---|
| `url` | 是（与 title 不能同空） | ≤2000 字节；无协议自动补 `https://`；仅 http/https；禁内嵌凭证；禁内网/回环/localhost 主机。违规 → `400` 且 `code:"invalid_url"` |
| `title` | 否 | ≤200 字；空则用 url 作标题 |
| `linkType` | 否 | 白名单 `下载直链/普通网址/网盘/磁力`，非法/空自动判定，不报错 |
| `groupName` / `platform` | 否 | 逗号/换行分隔多值，去重最多 3 个、每原子 ≤200 字；groupName 空为「未分类」 |
| `tags` | 否 | string[]，元素可再拆分、剥 `#`，去重最多 10 个、每个 ≤24 字 |
| `remark` | 否 | ≤2000 字（items 内无 summary 字段，传了忽略） |
| `version` / `extractCode` / `expireAt` | 否 | 各 ≤100 字，expireAt 不验格式 |
| `subLinks` | 否 | string[]，逐条规范化，非法条目静默丢弃，去重最多 20 条 |

兼容旧单条格式（顶层 `title/url/...`，`summary` 映射为 remark），新客户端只用 `items`。

去重：批内同 URL、与目标库已有链接主/附属 URL 相同者跳过（响应 `skipped[].reason` 说明原因，含「已被自动隐藏」情形）；部分重复不影响其余入库，全部重复 → `409`。IP 黑名单 → 403；非白名单 IP 每小时最多 10 批（按已落库批次计），超限 `429` 带 `Retry-After: 3600`；白名单豁免。整批以待审核状态入库，审核通过后才公开。

响应 `200 {id: 批次ID, code: 投稿编号, pending: true, accepted: 入库条数, skipped: [{url, reason}]|null, ids: 新链接ID数组}`；检出疑似变体重复时另有 `suspectedDuplicates`（最多 20 条）与 `suspectedDuplicateCount`（精确总数）。目前**没有凭 code 查询投稿状态的接口**。

### 4.5 POST /api/links/{id}/click — 点击信标

无请求体约定（不校验 Content-Type，空 body 可）。渠道由 query 参数 `channel` 决定，与公开读接口风格一致：`?channel=client` 时仅当链接当前 **client 渠道**公开可见时累计点击（仅 client 可见库的点击由此计数）；不带或其它值保持 web 渠道现状（网页信标不变）。不存在/隐藏/待审/该渠道不可见均不计数。除 id 非正整数返回 400 外**恒 204 无体**（含维护模式、限流、DB 错误），无法判断是否计数。限流（1 分钟窗口）：有效点击 120 次/IP，无效 id 30 次/IP 且全站 300 次。

### 4.6 POST /api/share-box — 收纳箱分享铸码

前置：维护 503；收纳箱总开关关 403；Content-Type 非 JSON 415；请求体上限 64KiB。限流：20 次/10 分钟/IP，另每日成功铸码上限默认 10 次/IP/日（Asia/Shanghai 自然日，超管可改，0=不限），超限 429。

请求体 `{"linkIds": int[]}` 必填：去重保序、丢弃 ≤0；去重后 0 个或 >200 个 → 400；仅保留 web 公开可见 id（不可见静默过滤），过滤后 0 个 → 400。

响应 `200 {code: 12位短码, url: "/s/{code}"（相对路径）, count: 实际收录数, requested: 去重后请求数, expiresAt}`。有效期默认 90 天（超管可配 1–3650 天）。

### 4.7 POST /api/feedback — 问题反馈

前置：维护 503；反馈开关关 403；Content-Type 非 JSON 415；请求体上限 64KiB。请求体：`type` 必填，枚举 `link_broken|content_error|suggestion|other`；`content` 必填 ≤2000 字；`contact` 可选 ≤200 字；禁控制字符（换行/制表除外）。每 IP 每小时默认 5 条（超管可改，0=不限），超限 `429` 带 `Retry-After: 3600`。响应 `200 {ok: true}`（无 id 返回）。

### 4.8 GET /rss.xml — RSS 订阅源（非 /api）

公开端口匿名，含 HEAD。Query：`featured=1` 精选源、`hot=1` 累计热门、`hot=week` 近 7 天热门（featured 优先；对应 Tab 关闭时忽略回退最新源）；固定最多 50 条，web 渠道可见性。RSS 总开关关 → 404 纯文本；维护模式 → 503 HTML。

响应 RSS 2.0 XML（`application/rss+xml`）：`channel{title, link, description, language, lastBuildDate, item*}`，`item{title, link, description?, category*, pubDate?, guid(isPermaLink=false, urn:durlinks:link:{id})}`。仅标题/链接/摘要/分组/创建时间。带 `Cache-Control: public, max-age=300` 与强 `ETag`（支持 `If-None-Match` → 304），最新源另带 `Last-Modified`。无限流。

### 4.9 GET /s/{code} — 收纳箱分享页（非 /api）

公开端口匿名，服务端渲染 HTML（非 JSON），含 HEAD。条目按收藏顺序、每次访问复检 web 可见性（已隐藏/删除的自动消失，可能少于铸码时 count）。code 不存在/过期/内容为空 → 404 友好页（不区分不存在与过期）；维护模式 503 HTML。响应头 `Cache-Control: no-cache`、`X-Robots-Tag: noindex, nofollow`。**分享内容无 JSON 读取接口。**

### 4.10 GET /api/site-info — 公开站点信息（客户端启动探针）

公开端口匿名，**维护模式下仍 200**。只含展示字段与开关，不含限额、通知配置等管理字段（管理形态见 6.6）。站名/副标题未设置时回填内置品牌（`DurLinks-demo` / `链接仓库`），客户端可直接渲染；`logoUrl`/`faviconUrl` 为相对公开 base URL 的路径，恒有值（自定义图标时带 `?v=<版本>`，否则内置图标）。公告与维护文案仅在对应开关启用时返回正文，关闭时 `text` 为空串。

响应 `200`：

```json
{
  "name": "DurLinks-demo", "shortName": "DurLinks-demo", "subtitle": "链接仓库",
  "contact": "", "icp": "", "copyright": "",
  "logoUrl": "/assets/logo.png", "faviconUrl": "/assets/favicon.ico",
  "defaultLanguage": "zh-CN",
  "announcement": {"enabled": false, "text": ""},
  "features": {"submitEnabled": true, "feedbackEnabled": true,
    "featuredTabEnabled": true, "hotTabEnabled": true,
    "rssEnabled": true, "shareBoxEnabled": true},
  "pageSize": 20, "defaultSort": "latest", "shareExpireDays": 90,
  "maintenance": {"enabled": false, "text": ""}
}
```

`defaultLanguage` ∈ `zh-CN/en/zh-TW`；`defaultSort` ∈ `latest/hot/featured`；`pageSize` 为前台默认每页条数（10–100）。客户端应据 `features` 显隐投稿/反馈/精选/热门/RSS/收纳箱入口，据 `maintenance.enabled` 显示维护提示并暂停数据请求。注意：`shortName` 未设置时回退为 `name`，恒非空；公告/维护开关启用但文案为空时 `text` 为空串，客户端用自带默认文案兜底；`defaultSort` 是管理员设定值本身，即使对应精选/热门 Tab 关闭也照样生效于默认列表排序（与公开列表接口行为一致），客户端不要自行降级。本节与 4.11 仅支持 GET（HEAD 返回 403），探活请用 GET。

### 4.11 GET /api/version — 版本探针

公开端口匿名，**维护模式下仍 200**。响应 `200 {"name":"DurLinks-demo","version":"1.9.1","apiVersion":1}`：`name` 为产品品牌（非配置站名，用于确认连对了服务端），`version` 为应用版本（`AppVersion`），`apiVersion` 为接口契约版本整数，仅在公开/客户端接口破坏性变更时递增，与应用版本无关。

## 5. 认证与账号接口（管理端口）

通用：请求体上限 1MiB；不校验 Content-Type；维护模式不影响。密码在所有入口先 trim 首尾空白；用户名 trim 后精确匹配。

### 5.1 匿名接口

| 接口 | 说明 |
|---|---|
| `GET /api/auth/captcha` | 验证码 JSON 形式：`200 {id, svg, imageUrl: "data:image/svg+xml;base64,..."}`，不下发 Cookie，登录时回传 `captchaId`。限流与图片形式共享 90 次/分钟/IP，超限 429 |
| `GET /api/auth/captcha/image` | 验证码图片形式：返回 SVG（120×38）并下发 Cookie `durlinks_captcha`（5 分钟）；带该 Cookie 请求时覆盖生成新码（旧码失效）。网页登录用 |
| `GET /api/auth/mfa/check?username=` | 查询账号是否开 MFA：`200 {mfaEnabled: bool}`，用户不存在也返回 false。限流 30 次/10 分钟/IP。此接口可枚举用户名 MFA 状态，客户端不要依赖它做安全判断 |
| `POST /api/auth/login` | 登录，见下 |
| `POST /api/auth/mfa/login` | MFA 第二步，见下 |

验证码本体：4 字符（字符集无 I/O/0/1），大小写不敏感，TTL 300 秒，**单次使用**（校验即消费，答错/过期也作废）。

**POST /api/auth/login** 请求体 `{username, password, captchaCode, captchaId?, totpCode?}`（`captchaCode` 实际必填；`captchaId` 优先于 Cookie）。

- 用户不存在或密码错 → `401`「用户名或密码错误」（不区分）；密码对但账号禁用 → `403`。
- 未开 MFA → 直接发会话：`200 {token, username, role, mfaEnabled, mfaRequired: false}`，同时下发 Cookie `durlinks_token`（与 Bearer 同一 JWT，HttpOnly、SameSite=Strict、12 小时）。
- 开 MFA 且未带 `totpCode` → `200 {token:"", username, role, mfaEnabled:true, mfaRequired:true, mfaToken}`，不发会话。`mfaToken` 为服务端内存挑战：5 分钟、每账号同时仅一个（新发作废旧的）、最多试 5 次。
- 开 MFA 且带 `totpCode`（一步式）：码对发会话；码错 `401`「MFA 动态码错误」不降级为挑战；错误预算耗尽 `429`。
- 限流三层：IP 总量 60 次/5 分钟（与 MFA 第二步共享，成功也扣）；验证码答错 20 次/5 分钟/IP（不消耗密码失败额度）；密码失败按 IP+用户名计，10 分钟内第 10 次起锁定 5 分钟（锁定检查在验证码校验之后，锁定期内仍消费验证码），成功清零。

**POST /api/auth/mfa/login** 请求体 `{mfaToken, code}`（均必填）。成功同登录发会话。失败：`code` 为空 → `400`（不消耗挑战）；码错（含重放已用码）→ `401 {message, attemptsLeft}`；挑战失效（不存在/过期/被顶替/账号状态变化/试满 5 次）→ `401 {message, code:"challenge_dead"}`，应重走登录；账号错误预算（10 次/15 分钟，一步式与第二步共用）耗尽 → `429` 且挑战销毁。TOTP 防重放：同一时间步的码成功后不可再用（±30 秒窗口）。

### 5.2 登录后接口（需 Bearer；me 可用 Cookie）

| 接口 | 请求 | 响应/要点 |
|---|---|---|
| `POST /api/auth/logout` | 无体 | `200 {message:"已退出"}`；该账号全部 JWT 立即失效（API Token 不受影响），清 Cookie |
| `GET /api/auth/me` | 无 | `200 {username, role, mfaEnabled}`（取 DB 当前值） |
| `POST /api/auth/password` | `{currentPassword, newPassword}` | 新密码 trim 后 ≥8 字符且不得与当前相同，否则 400；当前密码错 400。成功 `200 {message:"密码已修改，请重新登录"}`，当前令牌随即失效且不发新令牌，须重新登录 |
| `POST /api/auth/mfa/setup` | `{password, regenerate?}` | 获取绑定密钥（每次都要验当前密码）。已开 MFA → 400。响应 `200 {secret, qrUri: "otpauth://totp/...", qrImage: "data:image/png;base64,..."}`。TOTP：SHA1、6 位、30 秒。已有待绑密钥且未要求 regenerate 时幂等返回同一密钥 |
| `POST /api/auth/mfa/verify` | `{code, password}` | 确认开启 MFA（先验密码再验码）。成功 `200 {message:"MFA 已开启"}`，当前令牌失效须重新登录。绑定校验不烧计数器，同一码可紧接着登录 |
| `POST /api/auth/mfa/disable` | `{code, password}` | 关闭 MFA，两者都必须正确，任一错/缺统一 400 不区分。成功 `200 {message:"MFA 已关闭"}`，密钥清除、当前令牌失效 |

改密与 MFA 三接口的密码校验共用 step-up 失败限流（IP+用户ID，规则同登录失败锁定），锁定后 429。

上表接口中 `logout`、改密、MFA 三接口拒绝 API Token 调用（403），`GET /api/auth/me` 可用 token。

### 5.3 API Token（原生客户端）

管理员在管理控制台「个人设置 → API Token」创建，填入原生客户端后客户端显示管理端功能（双模式见第 3 节）。明文形如 `dl_` + 43 位 base64url，**仅创建响应返回一次**，服务端只存 SHA-256 哈希，列表永不返回明文/哈希。权限跟随所属账号角色（每次请求回查，降权立即生效）；`scope=read` 只允许 GET/HEAD，写操作 403，且导出/下载类 GET（`GET /api/admin/audit-logs/export`、`GET /api/admin/export/opml`、`GET /api/admin/ai/enrich/export`）同样 403（空白导入模板 `GET /api/admin/import/template` 无数据，不在此列）；`scope=write` 可写（仍受超管门控与敏感操作密码二次确认）。整库备份/恢复与通知配置写入/测试对两种 scope 一律 403，见下条禁区。有效期创建时自选，缺省长期、最长 10 年；每账号最多 50 个（已过期的也占用名额，吊销后释放）。过期/吊销后 401。

失效与禁区（与 JWT 区分）：**超管重置所属账号密码、禁用该账号、删除该账号时，其全部 API Token 连带吊销**（禁用后再启用不复活，需重新创建）；本人改密、登出、MFA 开关不影响 token。Token 调用以下接口一律 403：token 管理三接口、改密、MFA setup/verify/disable、登出、**用户管理写接口**（`POST /api/auth/users` 及 `{id}` 下的删除/重置密码/改角色/禁用/关 MFA；`GET /api/auth/users` 列表可读，仍受超管门控）、**整库备份/恢复全部接口**（`/api/admin/data/*`，含备份列表与下载，不分 scope）、**通知配置写入与测试**（`PUT /api/admin/notify`、`POST /api/admin/notify/test`、`POST /api/admin/notify/digest/test`；`GET /api/admin/notify` 读配置可，仍受超管门控）。

| 接口 | 端口/鉴权 | 说明 |
|---|---|---|
| `GET /api/admin/api-tokens` | 管理端口，仅 JWT 会话 | 列表：普通管理员只看自己的，超管看全部。响应 `{items: [{id, name, remark, scope, expiresAt（null=长期）, lastUsedAt（null=从未使用）, createdAt, status: "active"\|"expired", ownerUsername}]}`。API Token 调用返回 403 |
| `POST /api/admin/api-tokens` | 管理端口，仅 JWT 会话 | 为自己创建。请求 `{name（必填，trim 后 1–100 字）, remark（可选，≤500 字）, scope: "read"\|"write"（必填）, expiresAt（可选，RFC3339 未来时间、最长 10 年，缺省/null=长期）}`；名称/备注含控制字符、超过每账号 50 个上限等校验失败 400。响应 `200 {token: 明文（仅此一次）, item: 同列表条目}` |
| `DELETE /api/admin/api-tokens/{id}` | 管理端口，仅 JWT 会话 | 吊销（删行即失效）。只能删自己的，超管可删任何人的；不存在/无权统一 404。响应 `200 {deleted:true}` |
| `GET /api/me` | **公开端口**，Bearer API Token 或 JWT | token 查用户信息：`200 {username, role, scope, tokenName, expiresAt（null=长期）, capabilities: {admin:true, write:bool, superAdmin:bool}}`。JWT 调用时 scope 为 `write`、tokenName 为空串、expiresAt 为 JWT 到期时间。无 token/无效/过期/账号禁用统一 `401 {message, code:"invalid_token"}`。管理端口不注册此路由（用 `/api/auth/me`）。公开数据接口行为不变，token 不解锁隐藏内容 |

创建/吊销记审计日志（`token.create` / `token.revoke`，含名称与 scope，不含明文/哈希）；token 执行的写操作在审计 detail 前缀标注 `［API Token「名称」#id］`，actor 仍为所属账号，可与本人会话操作区分。Token 的最后使用时间节流更新（距上次超过 1 分钟才写）。

## 6. 管理接口：核心资源（管理端口，需登录）

本节除标注「超管」外，普通管理员与超级管理员均可调用。通用语义：

- 全站隐藏库隔离：链接类接口默认排除全站隐藏库内链接，单条操作表现为 404，批量跳过并计 `skippedSiteHidden`；无库（NULL）历史行视为可见。例外见各条。
- undo 片段：hide/star/delete/move/copy 及分组重命名成功响应带 `undo`：实际变更时 `{"token":"<32位十六进制>","label":"...","expiresIn":30}`，无变更时 `null`。30 秒有效、内存存储、仅操作者本人可兑换（见 6.2 undo）。
- 路径 id 多数接口非正整数按不存在 404；例外 check-history、content-confirm、feedback 为 400。
- 字段长度上限按 Unicode 字符计（URL 按字节计处已注明），超限一律 400 不静默截断（导入管线与 AI 采用等例外见各节）。

### 6.1 GET /api/admin/stats — 仪表盘统计

无参数。响应扁平对象 10 个 int：`total`（未删除链接总数）、`hidden`、`aiCount`（AI 接入数）、`subCount`（投稿来源数，**不是待审核数**）、`tags`（被引用标签去重数）、`netdisk`（链接形式恰为「网盘」数）、`download`（「下载直链」数）、`groups`（分组原子去重数）、`siteHiddenLibraries`（全站隐藏库个数）、`siteHiddenLinks`（隐藏库内未删除链接数）。前 8 项排除全站隐藏库；只过滤已删除，不按投稿状态过滤（待审核行计入）。

### 6.2 /api/admin/links — 链接管理（18 个）

**GET /api/admin/links** 列表。Query 与公开列表基本同构（`page/pageSize` 默认 20、上限 1000；`q/group(s)/tag(s)/platform(s)/linkType/libraryId/importSource(s)/featured/hot/checkStatus` 规则同 4.1），另有：`id` 按主键取单条（编辑弹窗；待审核行即使库被全站隐藏也可查到）；`contentChanged=1` 只看内容已变标记行；`checkStatus=failed` 排除人工可用标记行；`channel` 传任何值无效果。可见范围：排除软删与全站隐藏库行，隐藏行、待审核行默认包含。默认排序 `sortOrder, id`。响应分页结构同 4.1，`LinkDto` 管理端全量填充（点击量、探测详情、记忆点、人工可用、内容变更等字段均为真实值；待审核行 tags 为空时用投稿标签快照填充）。

**POST /api/admin/links** 创建。请求体上限 2MiB，字段：

| 字段 | 必填 | 校验/语义 |
|---|---|---|
| `title` / `url` | 至少一项非空白 | title ≤200，空白用首行 URL 兜底；url 原始字节 ≤2000，可多行（首行主 URL），逐行拒危险协议（javascript/data/file 等）→ 400；magnet/ed2k/thunder、相对路径允许 |
| `libraryId` | 否 | 缺省落入第一个可见库；指定不存在/已删/全站隐藏库或无可见库 → 400 |
| `linkType` | 否 | ≤200、禁英文逗号；缺省「普通网址」；自由文本无白名单 |
| `groupName` / `platform` | 否 | 逗号多值，原子 ≤20、每原子 ≤200；groupName 缺省「未分类」；platform 缺省存 null、传 `""` 存空串 |
| `version`/`extractCode`/`expireAt` | 否 | 各 ≤100，expireAt 不验格式 |
| `summary`/`remark` | 否 | 各 ≤2000 |
| `memoryPoint` | 否 | ≤500，先 trim |
| `tags` | 否 | string[]，去重后 ≤50 个、单个 ≤100，自动建标签字典 |
| `subLinks` | 否 | `[{url, title?}]`，去重后 ≤20，单条 url ≤2000 字节、title ≤200；无 `://` 自动补 `https://`；危险协议静默丢弃 |
| `replaceId` | 否 | 自动隐藏替换确认，见下 |

普通重复 URL 不拦截、照常创建。唯一拦截是自动隐藏行：目标库存在因多次检测失效被自动隐藏、主 URL 相同的未删行时，未带 `replaceId` → `409 {message, code:"auto_hidden_exists", existingId}` 不创建；`replaceId` 等于该行 id → 原位替换（同 id，保留排序/创建时间/来源，取消隐藏，检测状态清零，tags/subLinks 全量重写，`memoryPoint` 缺省保留旧值）；不一致 → 400。

响应 `200 {id}`；与同库既有行构成相同/变体 URL 时额外带 `suspectedDuplicates`（最多 20 条）、`suspectedDuplicateCount`、`message`。新建行 `importSource=0`、排目标库末尾。

**PUT /api/admin/links/{id}** 更新（部分更新）。请求体上限 2MiB，全部字段**缺省或 null = 不改，传值（含空串）= 覆盖**，与创建默认值不同（传 `""` 不回落「普通网址/未分类」）。上限同创建。另有 `isHidden`（手动隐藏/显示，清自动隐藏标记，显示清失败连击）、`manualOk`（见下）、`libraryId`（传正数移库；**传 0/负数会落入第一个可见库、可能实际搬库**，与缺省不同）。副作用：首行 URL 实际变化时检测结论、人工可用标记、内容监测基线全清零，自动隐藏行同时取消隐藏；换域名清图标异步重抓。不做重复检查。待审核行可编辑，但传 `isHidden` 或改 `libraryId` 到其他库 → 400；并发冲突 → 409。响应 `200 {message:"已保存"}`（空 body 也成功）。

**DELETE /api/admin/links/{id}** 单条软删。待审核行可删（同时置已拒绝并重算批次状态）。响应 `200 {id, isDeleted:true, undo}`。

**PATCH /api/admin/links/{id}/hidden** 单条隐藏/显示。请求体 `{"hidden": bool}`，**缺省/空 body 等价 false（显示）**。待审核行 → 400。响应 `200 {id, isHidden, undo}`。

**POST /api/admin/links/{id}/star** 单条精选/取消。请求体 `{"starred": bool}` 必填（显式值非 toggle），缺省 400。待审核行可精选。响应 `200 {id, isStarred, starredSort, undo|null}`（状态未变 undo=null）。

**GET /api/admin/links/{id}/check-history** 检测历史。Query `page/pageSize`（默认 20、上限 1000）。全站隐藏库、已软删链接都可查；id 非正整数 400，不存在 404。响应分页结构，`items[]` 按检测时间倒序：`{id, checkedAt, status, source, httpCode, error, latencyMs, taskId|null, url, streakAfter|null, hiddenAfter|null, applied|null, contentChange}`（`applied=false` 表示浏览器结论被服务端压过未生效；旧数据部分字段为 null）。

**POST /api/admin/links/batch/star** 批量精选/取消。请求体上限 8MiB：`{"ids": int[], "starred": bool}`，starred 必填；ids 过滤 ≤0 并去重后为空 400、>1000 400。幂等，已是目标状态计 `unchanged`；隐藏库跳过计 `skippedSiteHidden`。响应 `200 {affected, unchanged, starred, skippedSiteHidden, undo|null}`。

**POST /api/admin/links/{id}/manual-ok** 单条人工可用标记。请求体 `{"manualOk": bool}` 必填。标记后固定 `checkStatus=ok, checkSource=manual`，此后探针结论只记历史不改判；仅自动隐藏行同时取消隐藏，手动隐藏不触碰；重复标记幂等保留原时间/操作人。取消标记回未检测；从未标记时 no-op。响应 `200 {id, manualOk, manualOkAt, manualOkBy, checkStatus, checkSource, isHidden, unchanged}`，不发 undo。

**POST /api/admin/links/batch/manual-ok** 批量人工可用。`{"ids", "manualOk"}`，校验同批量精选（去重后 ≤1000）。响应 `200 {affected, unchanged, skippedSiteHidden, manualOk, rows}`，`rows` 为每个合格 id 的操作后状态 `{id, manualOk, checkStatus, isHidden}`（新标记另带 `manualOkBy`），跳过/不存在的 id 不在其中，前端据此就地翻转对应行。

**POST /api/admin/links/{id}/content-confirm** 确认内容变更无误。无请求体。把最近观测提升为内容监测基线、清「内容已变」标记，幂等。id 无效 400，不存在/已删/隐藏库 404。响应 `200 {ok:true, changed: bool}`。

**POST /api/admin/links/featured/order** 精选手动排序。请求体 `{"ids": int[]}` 为期望相对顺序，服务端合并进全局精选序并重编号；每个 id 必须当前在管理端精选范围。空 400、原始长度 >1000 400、含无效/重复 400、任一 id 不在精选范围 → `409` 整单不写。响应 `200 {affected: 全频道精选总数, ordered: 提交条数, changed: 实际改写行数}`。

**PATCH /api/admin/links/batch/hidden** 批量隐藏/显示。`{"ids", "hidden"}`，hidden 缺省=false；原始 ids >1000 400，空返回 affected=0。待审核跳过计 `skippedPending`。响应 `200 {affected, hidden, skippedPending, skippedSiteHidden, undo|null}`。

**DELETE /api/admin/links/batch** 批量软删。**DELETE 带 JSON body** `{"ids": int[]}`，原始 ids >1000 400。响应 `200 {affected, deleted:true, skippedSiteHidden, undo|null}`。

**POST /api/admin/links/move** 批量移动到发布库。`{"ids", "targetLibraryId"}`：ids 空 400、原始 >500 400、目标库缺省/不存在/隐藏 400（不回落默认库）。已在目标库的行不动；待审核不移动计 `skippedPending`。特殊成功响应（无 undo）：全部已在目标库或仅剩待审核时 `200 {moved:0, skippedPending, skippedSiteHidden, message}`；无可移动且无待审核 → 400。正常 `200 {moved, skippedPending, skippedSiteHidden, undo}`。

**POST /api/admin/links/copy** 批量复制到发布库。DTO/校验同 move，上限 200。深拷贝字段/附属/标签/隐藏状态/来源/记忆点/人工可用标记；不复制精选、点击、检测结论；副本为普通行新 id，可复制到同库。响应 `200 {copied, skippedPending, skippedSiteHidden, undo}`（undo 软删未被改动的副本）。

**POST /api/admin/links/dedupe** 重复去重。请求体 `{"scope", "libraryId", "dryRun"}`：`scope="all"` 全库去重（仍只删同库内重复）；其他 scope 须 `libraryId>0`，该库全站隐藏 → 400。`dryRun=true` 只报告不删除。按首行 URL 归一键分组，每组保留 id 最小者，其余软删，无总量上限；待审核不参与计 `pendingSkipped`。响应 `200 {scanned, pendingSkipped, groups, duplicates, removed, kept, samples（最多 8 组）, message}`，不发 undo。

**POST /api/admin/links/undo** 兑换撤销令牌。请求体 `{"token": "<undo.token>"}`。字段级 CAS 撤销：只恢复仍等于操作留下值的字段，被他人改过的行跳过。响应 `200 {restored, skipped, label}`。令牌不存在/已用/过期 → `410`；他人未过期令牌 → `403` 且不消费。

批量上限计数口径差异：batch star/manual-ok 先过滤去重再判 1000；batch hidden/delete、featured/order、move（500）、copy（200）按原始数组长度判。

### 6.3 /api/admin/libraries — 发布库管理（7 个）

名称 ≤100 字、描述 ≤10000 字，请求体上限 1MiB。`LibraryDto` 同 4.3，管理端 `linkCount` 为真实未删除链接数。

| 接口 | 说明 |
|---|---|
| `GET /api/admin/libraries` | Query `includeHidden=1` 时包含全站隐藏库，否则只返回非隐藏库。响应 `LibraryDto[]` 按 `sortOrder, id` 排序 |
| `POST /api/admin/libraries` | 新建。`name` 必填，与未删除库（含隐藏库）精确同名 → 400；`description` 可选；`visibleOnWeb/visibleOnClient` 省略=false（新建默认两渠道不可见，须显式 true）；`isSiteHidden` 省略=false；`sortOrder` 省略/0=现有最大+1。响应 `200 LibraryDto` |
| `PUT /api/admin/libraries/{id}` | 编辑，**近全量覆盖**：`name` 必填；`description` 省略清空；渠道开关省略写 false；`isSiteHidden` 省略保留现值；`sortOrder` 省略/0 保留现值。响应 `200 {message:"已保存"}` |
| `POST /api/admin/libraries/channel` | 全库渠道开关。`{"channel":"web"\|"client", "visible": bool}`，visible 必须出现。作用于全部非全站隐藏库。响应 `200 {message, count}` |
| `POST /api/admin/libraries/order` | 排序。`{"ids": int[]}` 必填非空，允许部分列表（未提交保持原位），最后全库重编号。响应 `200 {message, count}` |
| `POST /api/admin/libraries/{id}/delete` | 删库（密码二次确认）。请求体 `{"password": 当前账号密码}`，密码错 → 400（先于库存在性检查）；删后无库剩余 → 400。单事务：库软删、库内链接全软删（待审核改已拒绝）、未导入识别任务目标库置空。响应 `200 {message, deletedLinks, rejectedPending, retargetedTasks}` |
| `DELETE /api/admin/libraries/{id}` | Legacy，恒 `400`「删除发布库需密码验证」，不删除。删库用上一条 |

### 6.4 /api/admin/categories — 分类字典（9 个）

`kind` 枚举：`group` 分组、`platform` 平台、`tag` 标签、`type` 链接形式（大小写不敏感，非法 400）。新建/重命名/合并的名称规范化：trim 后非空、≤200 字、不得含英文逗号；同一性按 trim+大小写不敏感。「在用」计数含全站隐藏库、隐藏链接、待审核投稿（标签含投稿标签快照）。

| 接口 | 说明 |
|---|---|
| `GET /api/admin/categories` | 响应 `{groups[], platforms[], tags[], linkTypes[]}`（字典条目，非链接反推） |
| `POST /api/admin/categories/{kind}` | 新建 `{"name"}`；已存在同名或仅大小写不同 → 409。响应 `200 {name}` |
| `PUT /api/admin/categories/{kind}` | 重命名 `{"oldName", "newName"}`，链接侧同步迁移；与另一条目仅大小写不同 → 409（请用合并）。响应 `200 {name, undo|null}`（undo 仅分组重命名） |
| `DELETE /api/admin/categories/{kind}?name=&force=1` | 删除。在用时 group/platform/type → 409；tag 无 force → `409 {message, inUse}`，force=1 删全部关联后删除。成功 `204` 无 body |
| `GET /api/admin/categories/{kind}/empty` | 空项检测：`200 {kind, label, total, empty: string[], emptyCount}` |
| `POST /api/admin/categories/{kind}/batch-delete` | 批量删空项 `{"names": string[]}`，按精确拼写匹配，去重后 >1000 400；在用/不存在进 skipped。响应 `200 {deleted[], skipped[]}` |
| `POST /api/admin/categories/{kind}/merge` | 合并 `{"to", "sources": string[], "from"?}`（sources 为空时 from 生效）；to 须已存在；sources ≤50。响应 `200 {to, moved, details[{from, to, moved}]}` |
| `POST /api/admin/categories/{kind}/merge-case-duplicates` | 大小写重复一键合并，无请求体。响应 `200 {mergedGroups, moved, details[]}` |
| `POST /api/admin/categories/tags/normalize` | 标签规范化（同义词收敛、噪声删除、等价合并），无请求体。响应 `200 {ok:true, renamed, merged, removed, message}` |

### 6.5 /api/admin/theme — 主题（3 个）

主题枚举：`cream`（默认）/`blue`/`dark`/`mint`。三接口响应同构：`{adminTheme, publicTheme, myTheme, effectiveTheme, isSuperAdmin}`；`myTheme` 为个人主题（`""`=跟随全站），`effectiveTheme` 个人优先于全站。

| 接口 | 鉴权 | 说明 |
|---|---|---|
| `GET /api/admin/theme` | Admin | 返回主题状态 |
| `PUT /api/admin/theme/me` | Admin | 改自己：`{"theme": 枚举或 ""}`，空=清除个人跟随全站；非法 400 |
| `PUT /api/admin/theme` | **超管** | 改全站：`{"adminTheme", "publicTheme"}` 两字段都必须传且合法，无部分更新 |

### 6.6 /api/admin/site-info — 站点信息与前台管控（6 个）

| 接口 | 鉴权 | 说明 |
|---|---|---|
| `GET /api/admin/site-info` | Admin | 响应：`name/shortName/subtitle/contact/icp/copyright`（未设置为空串，不回填默认）、`logoUrl/faviconUrl`（未上传为空串）、`shareDailyLimit`（默认 10，0=不限）、`shareBoxEnabled`（默认 true）、`feedbackEnabled`（默认 true）、`feedbackHourlyLimit`（默认 5，0=不限）、`defaultLanguage`（`zh-CN/en/zh-TW`）、`frontControls` 对象（见下） |
| `PUT /api/admin/site-info` | **超管** | 站点信息 6 字段**全量覆盖**（省略即写空串；上限依次 60/20/60/120/60/120 字，禁换行/控制字符）；其余字段指针语义省略保留：`shareDailyLimit` 0–1000、`shareBoxEnabled`、`feedbackEnabled`、`feedbackHourlyLimit` 0–1000、`defaultLanguage` 须精确枚举、`frontControls` 内部每字段省略保留。响应同 GET |
| `POST /api/admin/site-info/logo`、`POST /api/admin/site-info/favicon` | **超管** | 上传品牌图标：multipart 字段 `file`，≤512KiB，仅 PNG/ICO（按字节嗅探），PNG 尺寸 logo ≤1024×1024、favicon ≤512×512。响应 `200 {logoUrl, faviconUrl}` |
| `DELETE /api/admin/site-info/logo`、`DELETE /api/admin/site-info/favicon` | **超管** | 恢复内置图标，幂等。响应同上传 |

`frontControls` 子字段：`submitEnabled`（默认 true）、`announcementEnabled`（默认 false）、`announcement`（≤300 字）、`featuredTabEnabled/hotTabEnabled/rssEnabled`（默认 true）、`pageSize`（默认 20，10–100）、`defaultSort`（`latest/hot/featured`，默认 latest）、`maintenanceEnabled`（默认 false）、`maintenanceText`（≤500 字）、`shareExpireDays`（默认 90，1–3650）。

注意：目前**没有公开的站点信息读取接口**，只读客户端拿不到站名/Logo/默认语言/公告/开关状态，只能靠部署方配置。见第 11 节。

### 6.7 /api/admin/feedback — 问题反馈处理（3 个）

| 接口 | 说明 |
|---|---|
| `GET /api/admin/feedback` | Query：`status` 为 `unread/handled/all`（默认全部，非法 400）、`page` 默认 1、`pageSize` 默认 20（>200 回退 20，非钳制）。响应 `{items, total, page, pageSize, unread}`（无 totalPages；unread 为全局未处理数）。item：`{id, type, typeLabel, content, contact, ip, status（0未处理/1已处理）, createdAt, handledAt, handledBy}` |
| `POST /api/admin/feedback/{id}/handled` | 标记已处理，幂等（重复刷新处理人/时间）。id 非正整数 400，不存在 404。响应 `200 {ok:true, unread}` |
| `DELETE /api/admin/feedback/{id}` | 硬删除。响应 `200 {ok:true, unread}` |

### 6.8 投稿审核（11 个）

状态枚举：单条 `submissionState` 1 待审核/2 已通过/3 已拒绝；批次 `status` 0 待审核/1 全部通过/2 全部拒绝/3 部分通过；IP 规则 `kind` 0 无规则/1 白名单/2 黑名单。

**没有 `GET /api/admin/submissions` 投稿列表接口**（请求它落兜底 501）。投稿数据两级获取：先批次列表，再批次详情拿条目。待审核条目数无 API 暴露（批次响应只有各状态批次数）。

| 接口 | 说明 |
|---|---|
| `GET /api/admin/submissions/batches` | 批次列表。Query：`state`（-1 全部默认，0/1/2/3 批次状态，其他 400）、`page`、`pageSize`（默认 20，钳制 1–200；`size` 为兼容别名）、`q`（匹配编号/IP/批内标题或 URL）。响应 `{items: SubmissionBatchDto[], total, page, pageSize, counts: {"0":n,...}, ipRules}`（无 totalPages；counts 为全库各状态批次数）。批次 DTO：`{id, code, ip, itemCount, status, statusLabel, libraryName, createdAt（MM-DD HH:mm）, createdFull, preview（第一条未删除条目标题）}` |
| `GET /api/admin/submissions/batches/{id}` | 批次详情，一次返回全部条目（含已拒绝，靠 state 区分）。响应 `{batch, items: SubmissionItemDto[]}`；详情中 batch 的 `preview/createdFull` 恒为空串。条目 DTO：`{id, linkType, title, url, groupName, platform, version, remark, extractCode, tags[], subLinks[]（仅 URL）, state, stateLabel}`，无 summary/memoryPoint/expireAt/libraryId。可选 AI 存档字段 `aiRecog/aiRecogAt/aiRecogStale` |
| `POST /api/admin/submissions/{id}/approve`、`POST /api/admin/submissions/{id}/reject` | 单条审核，路径 id 为**链接 id**。请求体可选（上限 512KB）`{"useAi": bool, "items": [aiAdoptItem]}`，不接受编辑字段（改内容走链接更新接口）；reject 时 body 仍解析但忽略。仅处理待审核条目，已处理 → 409。响应 `200 {id, state: 2\|3, adopted}` |
| `POST /api/admin/submissions/batches/{id}/recognize` | 批次 AI 识别，无请求体，**同步**执行（4 并发，总预算 25 秒；无 LLM 配置走页面信息兜底仍 200；单条失败不使整批失败）。只写待审核条目的识别存档，不改链接内容。响应 `200 {id, items: [{linkId, url, title, linkType, groupName, platform, summary, memoryPoint, version, remark, extractCode, expireAt, subLinks[], tags[], recognized, reason, hasInfo, state, recognizedAt?}]}` |
| `POST /api/admin/submissions/batches/{id}/approve`、`POST /api/admin/submissions/batches/{id}/reject` | 整批审核，路径 id 为批次 id。请求体同单条（approve 可带 AI 采用）。只处理仍待审核条目；全部已决定 → 409。响应 `200 {id, affected: 本次决定条目数, approved, adopted}` |
| `POST /api/admin/submissions/batches/decide` | 多批批量审核。请求体上限 64KB：`{"ids": [批次id], "approve": bool}`，ids 原始长度 ≤100，**approve 缺省 false 即拒绝**，不支持 AI 采用。逐批独立事务，部分成功常态。响应 `200 {affected: 决定条目总数, approved, failed: [批次id], already: [批次id]}` |
| `GET /api/admin/submissions/ips` | IP 统计与规则。Query：`onlyWhite=1` 只保留白名单 IP、`limit` 默认 100（1–500，>500 重置 100）。响应 `{stats: [{ip, batches, items, lastAt, kind, kindLabel, note}], rules: [...]}`。注意 rules 字段名为 **PascalCase**：`{ID, IP, Kind, Note, CreatedAt}` |
| `POST /api/admin/submissions/ips` | 设置/删除规则。请求体上限 8KB：`{"ip", "kind", "note"}`，ip 为单 IP 或 CIDR；kind 1 白名单/2 黑名单/**0=删除规则**（缺省即 0，漏传变删规则）。按 IP upsert，幂等。响应 `200 {ip, kind}` |
| `DELETE /api/admin/submissions/ips/{ip}` | 删除规则，路径 ip 需 URL 编码（CIDR 的 `/` 编码为 `%2F`），不校验格式、不存在也成功。响应 `200 {ip}` |

AI 采用结构 `aiAdoptItem`（单条/整批 approve 共用）：`{linkId, fields: string[], mode, title/linkType/groupName/platform/version/summary/remark/memoryPoint/extractCode/expireAt: string, subLinks: string[], tags: string[]}`。`fields` 为勾选字段枚举（同名字段列表），缺省按旧逻辑只采用 title+tags，`[]`=都不采用；`mode="append"` 追加合并，其他为覆盖。AI 值为空不采用（不能清空原内容）；超限静默截断；`expireAt` 须真实日期否则整字段丢弃。`adopted` 按至少一字段实际写入的条目数计。

## 7. 管理接口：导入、识别任务、图标（管理端口，需登录）

导入通用约定：

- Query `?dryRun=1|true` 为预演（只算不写，响应含 `dryRun:true`，其余值视为正式导入）；`?libraryId=` 缺省为第一个全站可见发布库，指定库不存在/已删/全站隐藏 → 400（Excel 两接口宽松解析、非法回退默认库；书签/OPML 严格解析、非法 400）。
- 导入报告语义（多接口共用管线）：`imported+skipped+failed=total`（取消时除外），部分失败仍 200。`failures[]={row?, title?, url?, reason}` 最多回 20 条、计数精确；`replaceable[]` 是 skipped 子集（与自动隐藏失效链接同 URL、可事后确认替换，见 7.4）；`suspectedDuplicates[]` 最多 20 条，是 imported 子集（URL 变体疑似重复，照常导入）。无内容时这些数组可能为 `null`。去重按 URL 精确匹配；同步导入全局串行化，并发排队而非报错。
- 链接字段上限（导入逐行判失败；任务行编辑时静默截断）：标题 200、摘要 2000、备注 2000、记忆点 500、链接形式 200、版本/提取码/有效期各 100、URL ≤2000 字节、分组/平台各 ≤20 原子且每原子 ≤200、标签 ≤50 个且每个 ≤100、附属链接 ≤20 个。
- 上传 multipart 文件字段名统一 `file`；缺文件/超 body 上限一律 `400 未上传文件`。

### 7.1 直接导入与同步识别

**POST /api/admin/import/links** 直接批量导入（同步）。Query `libraryId?`、`dryRun?`。请求体为 JSON 数组 `LinkInfoDto[]`，上限 16MiB、1–500 条。元素字段全可选：`title, url, rawText, linkType, groupName, platform, summary, memoryPoint: string`，`tags: string[]`（无 version/remark/extractCode/expireAt/subLinks，传了丢弃）。`rawText` 优先逐行抽 URL。导入来源记 AI。响应 `200 {dryRun, total, imported, skipped, failed, replaceable, replaceableCount, failures, source:"AI接入", suspectedDuplicates, suspectedDuplicateCount, message}`；预演时 imported 为「将新增」数。

**POST /api/admin/import/links/parse** 同步识别预览（不落库）。请求体上限 4MiB：`{text: string}`，按行切分仅保留含链接的行（http/https/ftp/thunder/magnet/ed2k），链接行 >100 → 400。4 并发识别，整请求总预算 25 秒；超时/模型失败行降级兜底，请求仍 200；未配模型时全部兜底（`recognized:false`）。响应 `200` 数组，顺序与输入链接行一致，每项 `{rawText, title, linkType, groupName, platform, summary, tags, memoryPoint, version, remark, extractCode, expireAt, subLinks: string[], recognized}`，另按需 `summaryFrom`（`local|github|page|ai`）、`reason`。

### 7.2 AI 识别任务 /api/admin/import/tasks（10 个）

共享结构：`ImportTaskDto{id, libraryId, libraryName, status, itemCount, doneCount, message, text（原始粘贴文本）, items: TaskItem[]|null, preview, createdAt, updatedAt}`；`TaskItem{rawText, url, title, linkType, groupName, platform, summary, memoryPoint, version, remark, extractCode, expireAt, reason, tags[], subLinks[]（仅 URL）, recognized, summaryFrom?}`。

状态枚举 `status ∈ {running, importing, ready, failed, imported, cancelled}`：识别结束恒为 `ready`（部分行失败亦然）；`failed` 仅无可识别链接或重启重置；`importing` 为导入认领瞬态；`ready/failed` 可导入可取消，`cancelled` 不可导入但重试可恢复，`imported` 终态。无推送，轮询列表 `counts.running` 或详情进度（官方前端 2.5 秒）。指向全站隐藏库的任务在列表不可见，详情/编辑/重试/导入返回 404，取消/删除仍允许。

| 接口 | 说明 |
|---|---|
| `GET /api/admin/import/tasks` | 列表。Query：`page`、`pageSize`（默认 20，钳制 1–100）、`status`（六状态之一，其他 400）、`q`（原文/识别行/消息子串搜索）。响应 `{items, total, page, pageSize, counts:{total, running, importing, ready, failed, imported, cancelled}}`；列表项 `items=null`、`preview` 为前 2 行标题拼接，`text` 仍全文；counts 为全局计数不受过滤影响 |
| `POST /api/admin/import/tasks` | 创建任务（异步）。请求体上限 4MiB：`{text, libraryId?}`，含链接行须 1–100 行；libraryId 缺省取第一个可见库，指定无效 400。立即返回 `ImportTaskDto`（通常 `status:"running"`），后台 4 并发识别，单行模型超时 60 秒 |
| `POST /api/admin/import/tasks/batch-import` | 批量导入任务（同步），各进自身目标库。请求体上限 1MiB：`{ids: int[], dryRun: bool}`，ids 1–100 个。running/imported/cancelled/隐藏库/空行计 `ignored`。响应 `200 {tasks, imported, skipped, failed, ignored, message, replaceable, failures, suspectedDuplicates, suspectedDuplicateCount}`（预演另含 `dryRun, total, replaceableCount`）；成功任务数为 0 且有错误时返回 400 |
| `POST /api/admin/import/tasks/apply-default-library` | 批量改任务目标库。`{libraryId, excludeIds?}`，libraryId 必填且须可见库。把所有 ready/running/failed/cancelled、非隐藏库、不在 excludeIds 中的任务改指向该库；不持久化「默认库」设置本身。响应 `200 {updated, libraryId}` |
| `GET /api/admin/import/tasks/{id}` | 详情，含 text 与全部 items；running 时 items 为进度快照（未完成行为空对象）。id 非数字 400，不存在/隐藏库 404 |
| `PUT /api/admin/import/tasks/{id}` | 编辑行/目标库。请求体上限 8MiB，部分更新 `{libraryId?, items?, dryRun?}`：items 传数组整体替换（≤100 行，字段静默截断），空数组即清空。仅 importing 拒绝（409）；编辑 running 任务可能被 worker 回写覆盖。注意 `dryRun` 已声明但未被使用，传 true 仍真实写入。响应更新后 DTO |
| `DELETE /api/admin/import/tasks/{id}` | 硬删。识别中/importing → 409；不存在也返回 200（幂等）。响应 `200 {deleted:true}` |
| `POST /api/admin/import/tasks/{id}/retry` | 重试/恢复。cancelled 且已有识别行 → 直接恢复 ready，响应 `{started:true, restored:true}`；其余清空重跑，响应 `{started:true}`。未拦截 imported（已导入任务重试会重识别回 ready，靠 URL 去重） |
| `POST /api/admin/import/tasks/{id}/import` | 导入单个任务。请求体上限 16MiB，空 body 合法：`{libraryId?, items?, dryRun?}`。仅 ready/failed 可导入，其他状态 409。真实导入跑完即置 imported（即使全部跳过/失败）。响应含 imported/skipped/failed/message/libraryId/replaceable/failures/suspectedDuplicates 等（预演另含 dryRun/total/replaceableCount） |
| `POST /api/admin/import/tasks/{id}/cancel` | 取消导入。仅 ready/failed → cancelled（行保留），已 cancelled 幂等 200，running/importing/imported → 409。响应 `200 {cancelled:true, status:"cancelled"}`，恢复走 retry |

### 7.3 Excel / 书签 / OPML 导入

| 接口 | 说明 |
|---|---|
| `GET /api/admin/import/template` | 下载 xlsx 导入模板（`application/vnd.openxmlformats-officedocument.spreadsheetml.sheet`，`Cache-Control: no-store`）。可用 Cookie 直链下载 |
| `POST /api/admin/import/excel` | 同步导入。Query `libraryId?`（宽松）、`dryRun?`；multipart `file` 必填，文件 ≤10MB、body ≤16MB。响应 `{dryRun, total, imported, skipped, failed, message, replaceable, replaceableCount, failures, suspectedDuplicates, suspectedDuplicateCount}` |
| `POST /api/admin/import/excel/jobs` | 异步大文件导入。文件 ≤64MB。正式导入立即返回 `{started:true, status}`，全局单例无 job id，已有任务在跑 → 409；`dryRun=1` 时同步预演不建任务。取消为协作式，已入库保留 |
| `GET /api/admin/import/excel/jobs/status` | 轮询。返回 `{running, fileName, processed, total, imported, skipped, failed, message, cancelRequested, startedAt, finishedAt, replaceable?, failures?, suspectedDuplicates?, suspectedDuplicateCount?}`。无状态枚举，靠 running+message；内存状态重启丢失。官方前端 1 秒轮询 |
| `POST /api/admin/import/excel/jobs/cancel` | 请求取消。成功 `{cancelling:true}`；无运行任务 400 |
| `POST /api/admin/import/bookmarks` | 书签导入（Netscape HTML）。Query `libraryId?`（严格）、`dryRun?`；文件 ≤20MB、条目 ≤10000；同时只允许一个书签/OPML 导入，并发 → 409。文件夹路径作分组，剥浏览器根文件夹一层；只收 http/https |
| `POST /api/admin/import/opml` | OPML 导入，规则同书签。读 outline 的 `text/title`、`htmlUrl`（缺则 `xmlUrl` 计 feedURLs）；仅 UTF-8/ASCII，其他编码 400 |

书签/OPML 响应：`{dryRun, replaceableCount, imported, skipped, failed, skippedNonHTTP, skippedInvalid, degraded, feedURLs, total, truncated, cancelled, message, replaceable, suspectedDuplicates, suspectedDuplicateCount, failures}`。

Excel 解析规则（同步/异步共用）：取第一个名字含「导入」的工作表，否则第一张；首行表头按列名匹配，未知列忽略。识别列：序号、链接形式、分类、名称、链接、附属链接、提取码、网盘过期时间、平台、版本、备注、AI摘要、标签、添加时间、记忆点（别名内部备注）、人工可用、人工标记人。数据行 ≤50000，超限整文件 400；单行字段超限该行失败。

### 7.4 POST /api/admin/import/replace-hidden — 替换自动隐藏链接

用导入报告的 `replaceable` 候选原位替换自动隐藏失效链接（同 id、保留原库与排序，不合并）。请求体上限 2MB：`{items: [ReplaceLinkItem]}`，1–500 条。`ReplaceLinkItem{existingId（必填）, existingTitle（仅回显）, url（必填）, title, linkType, groupName, platform?, version?, extractCode?, expireAt?, remark?, summary?, memoryPoint?（null=保留旧值，空串=清空）, subLinks[{url, title?}], tags[]}`。响应 `200 {replaced, skipped: [标题]|null, skippedReasons:{overLimit, recovered, notFound, invalid, other}, message}`；逐条独立事务，单条过期只跳过计数。

### 7.5 /api/admin/link-icons — 站点图标补全（4 个）

| 接口 | 说明 |
|---|---|
| `GET /api/admin/link-icons?ids=1,2,3` | 按 id 查图标：ids 逗号分隔或重复参数，最多前 200 个。响应 `{items:[{id, iconUrl}]}`，不存在/已删/待审核/隐藏库 id 直接缺席，`iconUrl` 空串表示未解析出。用途：保存后短轮询取后台解析结果 |
| `POST /api/admin/link-icons/run` | 启动补图标。请求体上限 1MB：`{ids?, scope?: "selected"\|"all", limit?}`；scope 缺省时有 ids 为 selected、无 ids 为 all；limit 钳制上限 400。候选仅图标为空的行（已有图标不重跑）；候选 0 → 400；已有任务在跑 → 409。响应启动后状态快照。后台 4 并发 |
| `GET /api/admin/link-icons/status` | 轮询：`{running, scope, total, done, ok, failed, message, startedAt, finishedAt, cancelRequested}`。scope 还可能为 `"import"`（导入后自动补图标）。内存单例重启丢失。官方前端 1.2 秒轮询 |
| `POST /api/admin/link-icons/cancel` | 协作式取消。成功 `{cancelling:true}`；无运行任务 400 |

## 8. 管理接口：链接检测（管理端口，需登录）

检测状态枚举见 2.4。列表/计数/候选一律排除已删除、待审核、全站隐藏库；人工可用标记行按 ok 计。

| 接口 | 说明 |
|---|---|
| `GET /api/admin/checks` | 检测列表。Query：`status`（空=全部 / `unchecked` / `failed` / `contentChanged` / 具体状态，其他 400）、`q`、`libraryId`、`page`、`pageSize`（默认 50，别名 `size`，钳制 1–1000）、`grouped=1`（按库聚合，仅无 libraryId 时生效）。响应 `{items: CheckRowDto[], groups: CheckGroup[], grouped, total, page, pageSize, counts}`；分组模式 items 为空、每库一组聚合+最多 20 条预览。CheckRowDto：`{id, title, url, linkType, libraryId, libraryName, status, statusLabel, source（""\|server\|browser\|manual）, http, error, latencyMs, checkedAt, ai, aiAt, autoHiddenAt, manualOkAt, manualOkBy, contentChangedAt, contentChangeReason}`。counts 为全站口径：`{total, ok, failed, unchecked, unsupported, autohidden, browserFailed, contentChanged}` |
| `POST /api/admin/checks/run` | 提交检测任务。请求体上限 1MB：`{ids?, scope?: "selected"\|"all"\|"failed"\|"autohidden"（缺省 all）, source?: "server"\|"browser"（缺省 server）}`。校验 400：未知 scope/source、autohidden+browser（灰链只能服务端复核）、selected 无 ids、selected 原始 ids >500、目标为空。同 scope+source 已有活动手动任务时不新建，返回既有任务且 `deduplicated:true`（selected 需目标集合相同）；定时任务不参与去重。响应 `CheckTaskDto` 简版。服务端任务队列串行执行（6 并发，每轮 500 条，提交时冻结目标快照）；浏览器任务等管理页 claim |
| `GET /api/admin/checks/status` | 聚合轮询（兼容旧轮询）：`{running, scope, total, done, ok, failed, unsupported, message, startedAt, finishedAt, cancelRequested, taskId, queue: [CheckTaskDto]}`。数字来自 running 任务，无则取最近结束任务；queue 为全部活动任务。官方前端活动时 1.5 秒、空闲 10 秒轮询 |
| `POST /api/admin/checks/cancel` | 旧别名：停止当前 running 任务（不带 id），已检保留。成功 `{cancelling:true, taskId}`；无 running 400。指定任务用下方 stop/cancel |
| `POST /api/admin/checks/analyze` | AI 分析失败原因（同步）。请求体 `{ids?}`：缺省自动取失败链接；ids 原始长度 >1000 400；每轮最多实际分析 20 条，超出计 `skipped`。未配可用大模型 → 400。响应 `{analyzed, failed, skipped, skippedSiteHidden, message}`；全部失败 → 502，部分失败仍 200 |
| `GET /api/admin/checks/settings` | 定时检测设置：`{enabled, intervalHours, notify, aiAuto, lastRunAt, lastRunStatus, nextRunAt}`。无设置行默认 `{enabled:false, intervalHours:24, notify:true, aiAuto:false}` |
| `PUT /api/admin/checks/settings` | 全量覆盖四字段 `{enabled, intervalHours, notify, aiAuto}`；`intervalHours` 须 1–720 否则 400。lastRunAt/lastRunStatus 不可改。响应同 GET |
| `GET /api/admin/checks/tasks` | 检测任务列表。Query：`page`、`pageSize`（默认 20，钳制 1–100）、`status`（任务状态枚举，其他 400）。响应 `{items: [CheckTaskDto], total, page, pageSize, counts:{total, queued, running, paused, done, stopped, cancelled, failed}}` |
| `GET /api/admin/checks/tasks/{id}` | 任务详情（scope=selected 时含 targetIds）。id 无效 400，不存在 404 |
| `POST /api/admin/checks/tasks/{id}/pause` | 仅 running → paused，保留进度。成功返回更新后 DTO；非法转换 400 |
| `POST /api/admin/checks/tasks/{id}/resume` | 仅 paused → queued/running，清除认领 |
| `POST /api/admin/checks/tasks/{id}/stop` | 仅 running/paused → stopped，已检保留 |
| `POST /api/admin/checks/tasks/{id}/cancel` | 仅 queued → cancelled（行保留可审计）；running 须用 stop |

`CheckTaskDto`：`{id, scope, source（server|browser）, origin（manual|scheduled）, singleRound, status, targetIds?（仅详情）, total, done, ok, failed, unsupported, message, createdAt, startedAt, finishedAt, queuePosition（活动 1 起，终态 0）, claimedBy?, claimedAt?, leaseUntil?, deduplicated?}`。任务状态：`queued → running → paused →（resume）queued/running`；`running|paused → stopped|done|failed`；`queued → cancelled`。重启时 running 回 queued 续跑。

### 8.1 浏览器检测执行器协议（claim / heartbeat / results）

浏览器源任务由管理页（或外部执行器）认领后自行探测上报。通用：`claimedBy` 必填（trim 后非空、≤128 字节、不得为保留值 `manual-pause`）；claim/heartbeat 请求体上限 64KB，results 1MB。任务非浏览器源 → 400；认领者不匹配 → 403；已被他人认领/手动暂停/租约过期/上报冲突 → 409；其余（含未运行、终态认领、未知结果值）→ 400。

| 接口 | 说明 |
|---|---|
| `POST /api/admin/checks/tasks/{id}/claim` | `{claimedBy}` → `{task: CheckTaskDto, targets: [{id, url}]}`，一批最多 100 条。可认领 queued、自动暂停的 paused、租约过期的 running、同执行器重复认领（幂等续租）；手动暂停或他人持有有效租约 → 409；终态 → 400。无剩余目标直接置 done 返回空 targets。租约 60 秒 |
| `POST /api/admin/checks/tasks/{id}/heartbeat` | `{claimedBy}` → `CheckTaskDto`，续租 60 秒（官方前端每 20 秒）。非 running 400；认领者不匹配 403；租约过期 409 |
| `POST /api/admin/checks/tasks/{id}/results` | 上报一批结果：`{claimedBy, results: [{linkId, result: "ok"\|"unreachable"\|"timeout"\|"unsupported", latencyMs, detail?, url?}]}`，1–100 条。未知 result 整批 400 不落库；批外/重复/已记录 linkId 计 `skipped`。响应 `{task, accepted, skipped, nextTargets?, done}`，批报完且有剩余时给下一批。已 done 时重复上报最后一批幂等。浏览器结论 http=0、source=browser，不覆盖服务端判定、不恢复自动隐藏灰链 |

## 9. 管理接口：AI 补料与 LLM 配置（管理端口）

### 9.1 AI 补料 enrich（5 个）

| 接口 | 鉴权 | 说明 |
|---|---|---|
| `POST /api/admin/ai/enrich/{id}` | Admin | 单条补料（同步），无请求体。链接不存在/已删/待审核/隐藏库 → 404。无可用 LLM 时 GitHub 链接用仓库 About 兜底仍 200，否则 400。响应 `{tags[], summary, memoryPoint}`：tags 追加（只增不删，上限 4 个、每个 ≤50 字）；summary 覆盖（≤2000 字）；memoryPoint 草稿仅原字段为空并成功填入时回显。模型失败 → 502 |
| `POST /api/admin/ai/enrich/batch` | Admin | 批量补料（异步）。请求体上限 1MiB，全部可选：`mode`（`"all"` 覆盖摘要，其余按 `"missing"` 只填空）、`limit`（≤0 按 100，上限 200000）、`concurrency`（钳制 1–8，默认 3）、`libraryId`（0=全部库）、`linkIds`（非空只处理选中，此时 limit 忽略但 mode/libraryId 过滤仍生效）。无可用 LLM → 400；已有任务运行 → `409 {message, status}`。响应 `{started:true, status}` |
| `GET /api/admin/ai/enrich/batch/status` | Admin | 轮询：`{running, mode, selected, total, processed, succeeded, failed, skipped, message, startedAt, finishedAt, cancelRequested}`。无状态枚举，靠 running+message；内存状态重启清零。官方前端 1.2 秒轮询 |
| `POST /api/admin/ai/enrich/batch/cancel` | Admin | 恒 200 `{requested: bool, status}`：有任务运行 requested=true 并立即中断在途请求；无任务 requested=false 不报错 |
| `GET /api/admin/ai/enrich/export` | **超管** | 导出 xlsx。Query：`libraryId?`（缺省全部库，隐藏库 400）、`limit?`（默认/上限 200000）。内容为全部可导出链接（排除待审核与隐藏库），文件名 `links-export.xlsx`。可用 Cookie 直链下载 |

### 9.2 LLM 配置（10 个，全部超管）

共享 DTO（请求响应同构）：`{id, name, protocol, retryPolicy, maxRetries, retryOn[], apiEndpoint, apiKey, model, models[], isConfigured, isDefault, hasApiKey}`。

- `apiKey` 脱敏：响应已存密钥恒 `"********"`，未存 `""`，`hasApiKey` 表示是否已配置。回填保存时 apiKey 为 `""` 或 `"********"` 表示保留已存密钥，其他非空为新密钥。
- 归一化静默修正不报错：`protocol` ∈ `openai|anthropic|gemini|openai_responses`（含别名），未知按 openai；`retryPolicy` ∈ `default|transient|all`；`maxRetries` 钳制 0–10（省略即 0）；`retryOn` 白名单过滤，全无效回填默认五项；`models` 去重、单条截断 120 字、最多 30 条；`model` 须在 models 中否则取第一个。
- `apiEndpoint` 空允许（草稿）；非空无 scheme 自动补 `http://`，再做 SSRF 校验（禁 userinfo/query/fragment、禁元数据/链路本地地址，环回/私网允许以支持本地模型），非法 400。
- `isConfigured` = apiEndpoint、apiKey、model 三者均非空，服务端重算。

| 接口 | 说明 |
|---|---|
| `GET /api/admin/llm/configs` | 列表 `LlmConfigDto[]`，默认优先、id 升序 |
| `POST /api/admin/llm/configs` | Upsert。请求体上限 2MiB：`id<=0`/省略新建，`id>0` 更新（不存在 404）。`name` 空时更新保留旧名、新建取 model 名或「未命名配置」；其余字段整体覆盖。更新时改接口地址且未提供新 apiKey → 400。`isDefault=true` 设默认并清其他；传 false 不能取消默认（恒有且仅一个默认）。响应保存后 DTO |
| `DELETE /api/admin/llm/configs/{id}` | 响应 `{deleted: id}`；不存在 404。删默认时自动晋升（最早已配置者优先） |
| `POST /api/admin/llm/configs/{id}/default` | 设为默认，响应 `{defaultId: id}`；不存在 404 |
| `POST /api/admin/llm/configs/{id}/model` | 切换模型 `{"model": string}`，须已在 models 清单中否则 400。响应更新后 DTO |
| `GET /api/admin/llm/config` | Legacy：返回单个 DTO（默认优先序列中第一个已配置者；无配置返回空白模板） |
| `PUT /api/admin/llm/config` | Legacy：强制改写第一条配置并设默认，转调 upsert；无任何配置时 404，不能新建 |
| `POST /api/admin/llm/test` | 连通性探针。请求体 DTO（实际只用 id/apiEndpoint/apiKey/protocol）。恒 200 `{ok, message, latencyMs}`，探针失败也 200 且 ok=false。限流与 models/test-all 共用 10 次/分钟/IP，超限 429 |
| `POST /api/admin/llm/models` | 拉模型清单，请求/限流同 test。恒 200 `{ok, message, models: [{id, displayName: null}], latencyMs}` |
| `POST /api/admin/llm/test-all` | 一键全测：对全部已存配置各发一次最小真实生成请求（并发上限 4）。恒 200 `{total, okCount, results: [{id, name, model, ok, message, latencyMs}]}` |

探针密钥解析：传非掩码 apiKey 用它；为空/掩码用已存密钥，但仅当请求地址与已存地址一致，否则 400「已保存的密钥只能发往原接口地址」。

## 10. 管理接口：用户、审计、通知、数据（管理端口，全部超管）

本节全部接口普通管理员调用返回 `403`。

### 10.1 /api/auth/users — 用户管理（7 个）

响应 DTO `UserDto{id, username, role, mfaEnabled, disabled, createdAt}`，永不返回密码哈希/MFA 密钥。本节写接口拒绝 API Token 调用（403，含超管可写 token），只认登录会话；`GET` 列表可用超管 token。带 `{id}` 的接口共用校验：id 非正整数 400、不存在 404、目标是自己 403（文案各异）。请求体上限 1MiB。

| 接口 | 说明 |
|---|---|
| `GET /api/auth/users` | `200 UserDto[]`，按 id 升序 |
| `POST /api/auth/users` | 创建 `{username, password}`。新建恒为 Admin、未开 MFA、未禁用（不能创建超管、不能指定角色）。密码 trim 后 <8 字符 400；重名 409。响应 `200 UserDto` |
| `DELETE /api/auth/users/{id}` | 硬删除，其 API Token 同事务一并删除。删自己 403；删最后一个启用超管 403。响应 `200 {message}` |
| `POST /api/auth/users/{id}/reset-password` | 重置密码 `{password}`。对自己 403；目标是超管 403（超管密码不能被任何人重置）；与当前密码相同 400。目标全部会话失效，其全部 API Token 连带吊销 |
| `POST /api/auth/users/{id}/role` | 改角色 `{role: "SuperAdmin"\|"Admin"}`（精确字符串）。改自己 403；已是该角色 400；提升超管但目标未开 MFA 400；降级最后一个启用超管 403。目标全部会话失效 |
| `POST /api/auth/users/{id}/disabled` | 禁用/启用 `{disabled: bool}` 必填（缺失 400）。对自己 403；已是目标状态 400；禁用最后一个启用超管 403。禁用与启用都使旧 JWT 失效；禁用时其全部 API Token 连带吊销，启用不复活 |
| `POST /api/auth/users/{id}/mfa-disable` | 关闭目标 MFA（只能关不能代开）。对自己 403；目标超管 403；目标已禁用/未开 MFA 400 |

### 10.2 /api/admin/audit-logs — 审计日志（3 个）

条目 DTO：`{id, actor, actorId（0=匿名）, action, targetType, targetId（字符串）, detail, ip, createdAt}`。`action` 为 `<area>.<verb>` 形式（如 `auth.login`、`link.create`、`backup.restore`），`targetType` 无集中枚举，客户端按自由字符串处理。

筛选参数（列表与导出共用）：`actor`、`action` 精确匹配；`from`、`to` 接受 `YYYY-MM-DD`（按 UTC+8 整天）、RFC3339、无时区日期时间（按 UTC+8 解读），非法 400。

| 接口 | 说明 |
|---|---|
| `GET /api/admin/audit-logs` | 另有 `page`（默认 1）、`pageSize`（默认 20，上限 200）。响应 `{items, total, page, pageSize, totalPages}`，按时间倒序，超末页钳到末页 |
| `GET /api/admin/audit-logs/filters` | `200 {actors: string[], actions: string[]}`，去重升序、上限 200；actors 仅含已知账号 |
| `GET /api/admin/audit-logs/export` | CSV 下载（UTF-8 BOM，表头「时间,操作者,动作,对象,详情,IP」，时间为 UTC+8）。命中 >50000 条 → 400 不截断；导出本身记审计且不出现在本次文件内 |

### 10.3 /api/admin/notify — 通知配置（4 个）

`NotifyConfigDto` 字段：`dingEnabled, dingWebhook, dingSecret, mailEnabled, smtpHost, smtpPort, smtpUser, smtpPassword, mailFrom, mailTo, useTls, template, hasPassword, digestEnabled, digestCron, digestLastSentAt, digestLastDeliveredAt, digestNextRun, matrix{submissionDing, submissionMail, checkDing, checkMail, feedbackDing, feedbackMail}, checkTemplate, feedbackTemplate`。

脱敏：`dingSecret`/`smtpPassword` 有值恒 `"********"`；`dingWebhook` 仅掩码 query 中的 access_token。`digestCron` 空回填默认 `"0 9 * * 1"`（周一 9 点）。`matrix` 默认六格全 true，渠道总开关关闭时矩阵再开也不发。`PUT` 保存与两个 test 接口只认登录 JWT 会话，API Token 一律 403；`GET` 读配置 token 可用（仍受超管门控）。

| 接口 | 说明 |
|---|---|
| `GET /api/admin/notify` | `200 NotifyConfigDto`（脱敏） |
| `PUT /api/admin/notify` | 保存，请求体上限 32KiB，**全量替换语义**：非指针字段缺失即零值，空体 PUT 会把钉钉/邮件/周报全部关掉，客户端必须先 GET 再整表回写。例外：`dingSecret/smtpPassword` 为空或掩码表示保留原值；`dingWebhook` 回传掩码值保留原值、传空字符串清空；`matrix/checkTemplate/feedbackTemplate` 省略保留现值。校验 400：cron 非法/间隔 <1 天、启用钉钉但 webhook 空或非安全公网 URL、启用邮件但 smtpHost/mailTo 空或 smtpPort 不在 1–65535、模板 >1000 字。响应保存后 DTO |
| `POST /api/admin/notify/test` | 用已保存配置测试发送（绕过矩阵，两个已启用渠道都发）。成功 `200 {ok:true}`；两渠道都未启用 400；发送失败 `502` |
| `POST /api/admin/notify/digest/test` | 周报试发（不要求 digestEnabled，不推进水位）。成功 `200 {ok:true, count, preview}`；发送失败 502 且仍带 count/preview |

### 10.4 /api/admin/data — 数据备份（5 个）

备份条目 `{name, size, createdAt, kind: "postgres"|"sqlite"}`。PostgreSQL 用 pg_dump（`.dump`），SQLite 用 VACUUM INTO（`.db`）。备份/恢复/删除互斥，忙时 `409`。本节 5 个接口只认登录 JWT 会话，API Token（不分 scope）一律 403。

| 接口 | 说明 |
|---|---|
| `GET /api/admin/data/backups` | `200 {items, dir, engine, canRestore}`；items 按文件名降序；`dir` 为服务端绝对路径（客户端勿依赖/勿展示）；`canRestore` 仅 PostgreSQL 为 true |
| `POST /api/admin/data/backup` | 创建备份，响应 `200` 备份条目。忙 409；失败 500 + 原始错误文本 |
| `GET /api/admin/data/backups/{name}` | 下载文件流（支持 Range）。name 无效/不存在 404 |
| `DELETE /api/admin/data/backups/{name}` | 响应 `200 {deleted:true}`。不存在 404，忙 409 |
| `POST /api/admin/data/restore` | 恢复。请求体上限 1MiB：`{name, confirm}`，confirm trim 后必须精确等于「恢复」否则 400。响应 `200 {restored:true, safety: 恢复前自动备份名, message}`。仅 PostgreSQL 支持在线恢复；失败 500 + 原始错误文本。恢复后自动跑迁移 |

### 10.5 数据包与 OPML 导出

| 接口 | 说明 |
|---|---|
| `POST /api/admin/export/package` | 导出数据包 zip。请求体上限 1MiB：`{password: 当前账号密码}` 二次确认，密码错 400、失败过多 429。成功返回 zip（固定文件名 `durlinks-demo-export.zip`），内含 `links.xlsx`（全站可见库未删除链接，含隐藏与待审核，上限 200000 条）、`libraries.json`、`stats.json`、`README.txt`。全站隐藏库不导出，不含密码/密钥 |
| `POST /api/admin/import/package` | 导入数据包。multipart：`file`（zip 必填）、`password`（必填）、`libraryId`（可选目标库）；Query `?dryRun=1` 预演。限制：multipart 总 ≤16MiB、zip ≤10MiB、条目 ≤16 且仅允许四件文件名、解压总 ≤128MiB。全部链接导入所选/默认库，URL 全局去重；恢复后 importSource 一律变 0，保留添加时间/排序/标签/子链接/提取码/记忆点/人工可用标记，隐藏标记/检测数据/点击统计不恢复，待审核投稿直接发布。响应 `200 {imported, skipped, failed, librariesCreated, message, failures, suspectedDuplicates, suspectedDuplicateCount}`（预演另含 dryRun/total） |
| `GET /api/admin/export/opml` | 导出 OPML。Query `libraryId?`（严格校验，库不存在/隐藏 400）。范围：全站可见库、未隐藏、非待审核，上限 10000 条，超限截断并带响应头 `X-Export-Truncated: 1`；恒带 `X-Export-Count`。按首个分组组织嵌套文件夹 |

## 11. 客户端接入缺口与后续建议

以下为梳理中确认的现状缺口，按对客户端接入的影响排序。标注「已完成」的为 2026-12-20 双模式定版后已实现项，其余为建议，排期由维护者决定。

### P0（正式客户端接入前建议补齐）

1. ~~**API Token / 长期凭证**~~ **已完成**（见 5.3）：管理员创建、名称/备注/有效期自选、只读/可写可选、权限跟随角色、可吊销，公开端口 `GET /api/me` 查用户信息。
2. **接口版本化与 OpenAPI**：~~无版本查询接口~~ **版本探针已完成**（`GET /api/version`，见 4.11）；仍无 `/api/v1` 前缀、无 OpenAPI 描述。建议新接口进 `/api/v1`，并生成 OpenAPI 3 描述随仓库发布。
3. ~~**公开站点信息接口**~~ **已完成**（见 4.10）：`GET /api/site-info` 公开端口匿名，只含展示字段与开关，维护模式亦可用。
4. ~~**CORS 白名单**~~ 不需要：客户端定版为原生应用，不受浏览器跨域规则限制。

### P1（客户端体验与同步）

5. **增量同步**：链接无 `updatedAt` 暴露、无游标/变更流，客户端只能全量分页比对。建议公开列表支持 `updatedSince` + 稳定排序游标，并返回删除/隐藏的墓碑记录，或提供 `GET /api/links/changes`。
6. **公开列表缓存**：JSON API 无 ETag/Cache-Control。建议公开读接口加 ETag/Last-Modified，客户端可条件请求省流量（RSS 已有）。
7. ~~**点击信标支持 client 渠道**~~ **已完成**（见 4.5）：`POST /api/links/{id}/click?channel=client` 按 client 渠道可见性计数。
8. **分享内容 JSON 读取**：`GET /s/{code}` 只有 HTML。建议增加 `GET /api/share-box/{code}` 返回条目 JSON，供客户端内打开分享。
9. **投稿状态查询**：投稿返回编号 `code` 但无查询接口。建议增加凭 code 查询审核状态（注意防枚举：编号随机性 + 限流）。
10. **统一机器错误码**：错误只有中文 message，少数接口带 code。建议全接口补稳定 `code` 字段，message 仅作展示。
11. **幂等键**：写操作不幂等，超时重试可能重复创建。建议投稿/建链/导入等支持 `Idempotency-Key` 请求头。

### P2（一致性清理，改动需评估兼容）

12. 投稿批次时间格式为本地时区短格式、IP 规则字段为 PascalCase、反馈/投稿列表无 `totalPages`、公开 `linkCount` 恒 0 等不一致（见各节标注），新版本接口中统一。
13. 内存类异步任务（Excel 导入、补图标、批量补料）无状态枚举、重启丢失、无 job id；建议统一为 DB 任务 + 状态枚举（识别/检测任务已是此模式）。
14. Legacy 接口（`llm/config` 单数形式、恒 400 的删库 DELETE）在版本化时下线。

## 附录：路由清单（159 个）

鉴权列：`公开` = 公开端口匿名（`GET /api/me` 需带 token）；`匿名` = 管理端口匿名（白名单）；`Admin` = 需登录（普通/超级管理员）；`超管` = 仅超级管理员。


### 公开与认证（28 个）

| 方法与路径 | 鉴权 |
|---|---|
| `GET /api/links` | 公开 |
| `GET /api/filters` | 公开 |
| `GET /api/libraries` | 公开 |
| `GET /api/auth/captcha` | 匿名 |
| `GET /api/auth/captcha/image` | 匿名 |
| `GET /api/auth/mfa/check` | 匿名 |
| `POST /api/auth/login` | 匿名 |
| `POST /api/auth/mfa/login` | 匿名 |
| `POST /api/submit` | 公开 |
| `POST /api/links/{id}/click` | 公开 |
| `POST /api/share-box` | 公开 |
| `POST /api/feedback` | 公开 |
| `GET /api/me` | 公开（带 token） |
| `GET /api/site-info` | 公开 |
| `GET /api/version` | 公开 |
| `POST /api/auth/logout` | Admin |
| `GET /api/auth/me` | Admin |
| `POST /api/auth/mfa/disable` | Admin |
| `POST /api/auth/password` | Admin |
| `POST /api/auth/mfa/setup` | Admin |
| `POST /api/auth/mfa/verify` | Admin |
| `GET /api/auth/users` | 超管 |
| `POST /api/auth/users` | 超管 |
| `DELETE /api/auth/users/{id}` | 超管 |
| `POST /api/auth/users/{id}/reset-password` | 超管 |
| `POST /api/auth/users/{id}/role` | 超管 |
| `POST /api/auth/users/{id}/disabled` | 超管 |
| `POST /api/auth/users/{id}/mfa-disable` | 超管 |

### 管理：统计/审计/主题/站点信息/API Token（16 个）

| 方法与路径 | 鉴权 |
|---|---|
| `GET /api/admin/stats` | Admin |
| `GET /api/admin/api-tokens` | Admin（仅 JWT 会话） |
| `POST /api/admin/api-tokens` | Admin（仅 JWT 会话） |
| `DELETE /api/admin/api-tokens/{id}` | Admin（仅 JWT 会话） |
| `GET /api/admin/audit-logs` | 超管 |
| `GET /api/admin/audit-logs/filters` | 超管 |
| `GET /api/admin/audit-logs/export` | 超管 |
| `GET /api/admin/theme` | Admin |
| `PUT /api/admin/theme/me` | Admin |
| `PUT /api/admin/theme` | 超管 |
| `GET /api/admin/site-info` | Admin |
| `PUT /api/admin/site-info` | 超管 |
| `POST /api/admin/site-info/logo` | 超管 |
| `DELETE /api/admin/site-info/logo` | 超管 |
| `POST /api/admin/site-info/favicon` | 超管 |
| `DELETE /api/admin/site-info/favicon` | 超管 |

### 管理：链接与图标（22 个）

| 方法与路径 | 鉴权 |
|---|---|
| `GET /api/admin/links` | Admin |
| `POST /api/admin/links` | Admin |
| `PUT /api/admin/links/{id}` | Admin |
| `DELETE /api/admin/links/{id}` | Admin |
| `PATCH /api/admin/links/{id}/hidden` | Admin |
| `POST /api/admin/links/{id}/star` | Admin |
| `GET /api/admin/links/{id}/check-history` | Admin |
| `POST /api/admin/links/batch/star` | Admin |
| `POST /api/admin/links/{id}/manual-ok` | Admin |
| `POST /api/admin/links/batch/manual-ok` | Admin |
| `POST /api/admin/links/{id}/content-confirm` | Admin |
| `POST /api/admin/links/featured/order` | Admin |
| `PATCH /api/admin/links/batch/hidden` | Admin |
| `DELETE /api/admin/links/batch` | Admin |
| `POST /api/admin/links/move` | Admin |
| `POST /api/admin/links/copy` | Admin |
| `POST /api/admin/links/dedupe` | Admin |
| `POST /api/admin/links/undo` | Admin |
| `GET /api/admin/link-icons` | Admin |
| `POST /api/admin/link-icons/run` | Admin |
| `GET /api/admin/link-icons/status` | Admin |
| `POST /api/admin/link-icons/cancel` | Admin |

### 管理：投稿与反馈（14 个）

| 方法与路径 | 鉴权 |
|---|---|
| `POST /api/admin/submissions/{id}/approve` | Admin |
| `POST /api/admin/submissions/{id}/reject` | Admin |
| `GET /api/admin/submissions/batches` | Admin |
| `POST /api/admin/submissions/batches/decide` | Admin |
| `GET /api/admin/submissions/batches/{id}` | Admin |
| `POST /api/admin/submissions/batches/{id}/recognize` | Admin |
| `POST /api/admin/submissions/batches/{id}/approve` | Admin |
| `POST /api/admin/submissions/batches/{id}/reject` | Admin |
| `GET /api/admin/submissions/ips` | Admin |
| `POST /api/admin/submissions/ips` | Admin |
| `DELETE /api/admin/submissions/ips/{ip}` | Admin |
| `GET /api/admin/feedback` | Admin |
| `POST /api/admin/feedback/{id}/handled` | Admin |
| `DELETE /api/admin/feedback/{id}` | Admin |

### 管理：通知/导入/数据（32 个）

| 方法与路径 | 鉴权 |
|---|---|
| `GET /api/admin/notify` | 超管 |
| `PUT /api/admin/notify` | 超管 |
| `POST /api/admin/notify/test` | 超管 |
| `POST /api/admin/notify/digest/test` | 超管 |
| `POST /api/admin/import/links` | Admin |
| `POST /api/admin/import/links/parse` | Admin |
| `GET /api/admin/import/tasks` | Admin |
| `POST /api/admin/import/tasks` | Admin |
| `POST /api/admin/import/tasks/batch-import` | Admin |
| `POST /api/admin/import/tasks/apply-default-library` | Admin |
| `GET /api/admin/import/tasks/{id}` | Admin |
| `PUT /api/admin/import/tasks/{id}` | Admin |
| `DELETE /api/admin/import/tasks/{id}` | Admin |
| `POST /api/admin/import/tasks/{id}/retry` | Admin |
| `POST /api/admin/import/tasks/{id}/import` | Admin |
| `POST /api/admin/import/tasks/{id}/cancel` | Admin |
| `GET /api/admin/data/backups` | 超管 |
| `POST /api/admin/data/backup` | 超管 |
| `GET /api/admin/data/backups/{name}` | 超管 |
| `DELETE /api/admin/data/backups/{name}` | 超管 |
| `POST /api/admin/data/restore` | 超管 |
| `GET /api/admin/import/template` | Admin |
| `POST /api/admin/import/excel` | Admin |
| `POST /api/admin/import/excel/jobs` | Admin |
| `GET /api/admin/import/excel/jobs/status` | Admin |
| `POST /api/admin/import/excel/jobs/cancel` | Admin |
| `POST /api/admin/import/replace-hidden` | Admin |
| `POST /api/admin/import/bookmarks` | Admin |
| `POST /api/admin/import/opml` | Admin |
| `GET /api/admin/export/opml` | 超管 |
| `POST /api/admin/export/package` | 超管 |
| `POST /api/admin/import/package` | 超管 |

### 管理：检测（16 个）

| 方法与路径 | 鉴权 |
|---|---|
| `GET /api/admin/checks` | Admin |
| `POST /api/admin/checks/run` | Admin |
| `GET /api/admin/checks/status` | Admin |
| `POST /api/admin/checks/cancel` | Admin |
| `POST /api/admin/checks/analyze` | Admin |
| `GET /api/admin/checks/settings` | Admin |
| `PUT /api/admin/checks/settings` | Admin |
| `GET /api/admin/checks/tasks` | Admin |
| `GET /api/admin/checks/tasks/{id}` | Admin |
| `POST /api/admin/checks/tasks/{id}/pause` | Admin |
| `POST /api/admin/checks/tasks/{id}/resume` | Admin |
| `POST /api/admin/checks/tasks/{id}/stop` | Admin |
| `POST /api/admin/checks/tasks/{id}/cancel` | Admin |
| `POST /api/admin/checks/tasks/{id}/claim` | Admin |
| `POST /api/admin/checks/tasks/{id}/heartbeat` | Admin |
| `POST /api/admin/checks/tasks/{id}/results` | Admin |

### 管理：发布库/分类/LLM/AI（31 个）

| 方法与路径 | 鉴权 |
|---|---|
| `GET /api/admin/libraries` | Admin |
| `POST /api/admin/libraries` | Admin |
| `PUT /api/admin/libraries/{id}` | Admin |
| `POST /api/admin/libraries/channel` | Admin |
| `POST /api/admin/libraries/order` | Admin |
| `POST /api/admin/libraries/{id}/delete` | Admin |
| `DELETE /api/admin/libraries/{id}` | Admin |
| `GET /api/admin/categories` | Admin |
| `POST /api/admin/categories/{kind}` | Admin |
| `PUT /api/admin/categories/{kind}` | Admin |
| `DELETE /api/admin/categories/{kind}` | Admin |
| `GET /api/admin/categories/{kind}/empty` | Admin |
| `POST /api/admin/categories/{kind}/batch-delete` | Admin |
| `POST /api/admin/categories/{kind}/merge` | Admin |
| `POST /api/admin/categories/{kind}/merge-case-duplicates` | Admin |
| `POST /api/admin/categories/tags/normalize` | Admin |
| `GET /api/admin/llm/configs` | 超管 |
| `POST /api/admin/llm/configs` | 超管 |
| `DELETE /api/admin/llm/configs/{id}` | 超管 |
| `POST /api/admin/llm/configs/{id}/default` | 超管 |
| `POST /api/admin/llm/configs/{id}/model` | 超管 |
| `GET /api/admin/llm/config` | 超管 |
| `PUT /api/admin/llm/config` | 超管 |
| `POST /api/admin/llm/test` | 超管 |
| `POST /api/admin/llm/test-all` | 超管 |
| `POST /api/admin/llm/models` | 超管 |
| `GET /api/admin/ai/enrich/export` | 超管 |
| `POST /api/admin/ai/enrich/{id}` | Admin |
| `POST /api/admin/ai/enrich/batch` | Admin |
| `GET /api/admin/ai/enrich/batch/status` | Admin |
| `POST /api/admin/ai/enrich/batch/cancel` | Admin |

其余：`/api/admin/` 兜底（任意方法，未匹配的 `/api/admin/*` 返回 501，见 2.7）。清单合计 159 个具体路由 + 1 个兜底。
