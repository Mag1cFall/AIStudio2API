# Google AI Studio 私有协议

本文定义 AIStudio2API 使用的 Google AI Studio 私有协议、认证状态、WAA 运行时、JSON+protobuf 数组、增量事件、工具与媒体链。模型方法、限制和能力由账户的实时 `ListModels` 返回，公开 API 将原始结构投影为规范事件和兼容响应。

## 1. 协议范围、入口与公共头

| 用途 | 入口 | 格式 |
| --- | --- | --- |
| 页面 origin | `https://aistudio.google.com` | HTTPS |
| MakerSuite RPC | `https://alkalimakersuite-pa.clients6.google.com/$rpc/google.internal.alkali.applications.makersuite.v1.MakerSuiteService/<METHOD>` | `application/json+protobuf` |
| WAA RPC | `https://waa-pa.clients6.google.com/$rpc/google.internal.waa.v1.Waa/<METHOD>` | `application/json+protobuf` |
| BotGuard interpreter | `https://www.google.com/js/bg/<INTERPRETER_HASH>.js` | JavaScript |
| Drive discovery | `https://clients6.google.com/discovery/v1/apis/drive/v3/rest?pp=0&fields=…&key=<API_KEY>&%24unique=gc953` | JSON |
| Drive 上传 | `https://content.googleapis.com/upload/drive/v3/files?uploadType=multipart&key=<API_KEY>` | `multipart/related` |
| Drive resumable 上传 | `https://www.googleapis.com/upload/drive/v3/files?uploadType=resumable&fields=id` | 分块 HTTPS body |
| Drive 下载 | `https://www.googleapis.com/drive/v3/files/<FILE_ID>?alt=media` | HTTPS body |

MakerSuite 请求使用以下公共头：

| Header | 来源 |
| --- | --- |
| `content-type` | 固定为 `application/json+protobuf` |
| `user-agent` | 账户固定指纹的 Firefox UA |
| `x-user-agent` | 官网 gRPC-Web 标识 |
| `x-goog-api-key` | AI Studio 首页或当前官网请求动态值 |
| `x-goog-authuser` | 当前账户官网请求 |
| `x-aistudio-visit-id` | 首页初始化或当前官网请求 |
| `x-aistudio-g1-tier` | Pro 与 Ultra 账户由 `GetAiStudioBenefitTier` 返回值映射为 `TIER1` 或 `TIER2`，Free 与 Plus 账户不带 |
| `x-goog-ext-519733851-bin` | 当前官网请求动态值；SpiderMonkey WAA 后端由 `GetLoggingContext` 编码 |
| `authorization` | 三段 SAPISID 签名 |
| `cookie` | 当前账户对目标 RPC 可见的 Cookie |
| `origin`、`referer` | `https://aistudio.google.com` |
| `accept-language` | 账户 locale |

请求头 `x-goog-api-key` 是 AI Studio 页面使用的动态公共值，与用户创建的 Google Cloud API key 不同；免费网页链仍依赖 Cookie、SAPISID 签名和 WAA proof。

受 WAA 保护的 `GenerateContent` 由服务进程以 Firefox 159 网络形状经账户固定出口发送；其他 MakerSuite 与 Drive 请求使用同账户固定出口的 Go HTTP transport。`WAA_BACKEND=camoufox` 时受保护请求通过账户固定指纹 Camoufox 页面发送，保留原生 Firefox TLS、HTTP/2、请求头、Cookie 与页面指纹。

JSON+protobuf 使用数组表示 protobuf message。数组索引从 `0` 开始，protobuf field 从 `1` 开始，因此 field `N` 对应索引 `N-1`。Google 响应允许省略空槽并形成 `[,value]`；解码器先把省略槽规范化为 `null`，再从完整 JSON 根值中提取 repeated message。HTTPS chunk 仅提供字节序列，业务事件起止由数组结构确定。

协议核心使用以下 MakerSuite RPC：

| RPC | 用途 |
| --- | --- |
| `ListModels` | 读取模型、方法、限制、默认参数与能力选项 |
| `CountTokens` | 权威输入 token 计数 |
| `GenerateContent` | 文本、思考、函数、Google 工具、图片、语音与音乐 |
| `GenerateAccessToken` | 获取 Drive bearer token |
| `GetAppFolder` | 读取对话附件所在的应用文件夹 ID |
| `GenerateTitle` | 生成 API 试用页的对话标题 |

`GenerateTitle` 正文为 `["<提示词>","<回答>","<WAA_PROOF>"]`，没有回答时回答位为 null，响应为 `["<标题>"]`。

AI Studio 页面初始化还包含以下控制面 RPC：

| RPC | 用途 |
| --- | --- |
| `GetLoggingContext` | 页面日志上下文与条款同意状态 |
| `AcceptTerms` | 同意 AI Studio 条款 |
| `GetUserPreferences` | 用户偏好与欢迎状态 |
| `UpdateUserPreferences` | 更新欢迎状态等用户偏好 |
| `ListPromos` | 页面活动信息 |
| `GetAiStudioBenefitTier` | 账户权益枚举与 tier 请求头 |
| `ListRecentApplets` | 最近 Applet |
| `ListPrompts` | 提示词目录 |
| `GetUserRestrictions` | 账户限制 |
| `ListIncidentsHistory` | 服务事件记录；页面打开期间从启动时的那次请求起每 10 分钟请求一次 |

管理进程启动时加载账户并准备公共头。`POST /api/control/start` 刷新实时模型目录、预热 WAA Worker并启用数据面，业务能力随后按需调用对应 RPC。

本文中的数据面指处理公开 API 请求、可通过 Stop/Start 启停的生成服务。

## 2. SAPISID、Chrome DBSC、Cookie 与账户状态

### SAPISID 授权

`authorization` 由三个 Cookie 分别签名：

| 令牌标签 | Cookie |
| --- | --- |
| `SAPISIDHASH` | `SAPISID` |
| `SAPISID1PHASH` | `__Secure-1PAPISID` |
| `SAPISID3PHASH` | `__Secure-3PAPISID` |

三段使用相同的 Unix 秒级时间戳：

```text
source = "<TIMESTAMP> <COOKIE_VALUE> https://aistudio.google.com"
digest = lowercase_hex(SHA1(source))
token = "<LABEL> <TIMESTAMP>_<DIGEST>"
authorization = token_1 + " " + token_2 + " " + token_3
```

Cookie 的写回：

- MakerSuite 响应的 `Set-Cookie` 在响应头到达时与账户最新 `storage-state.json` 串行合并，并原子写回
- `WAA_BACKEND=spidermonkey` 时，页面载入与页面其他请求收到的 `Set-Cookie` 在载入完成时和之后每 30 秒写回一次
- `WAA_BACKEND=camoufox` 时，浏览器中的登录 Cookie 变化后立即写回，每次响应都轮换的 `SIDCC` 一类除外；账户的认证状态版本（`authGeneration`）已不是启动这个浏览器时的版本时不写回

签名、Cookie 选择和过期判断均以请求时重新读取的账户状态为准。

### Windows Chrome DBSC 导入

Windows Chrome 导入从 Profile 恢复 OAuth 与 Device Bound Session Credentials：

```text
Chrome Local State + Profile Preferences + Web Data/token_service
  -> Gaia ID、v20 refresh token 密文、wrapped binding key（可为空）
  -> 解开 App-Bound v20 主密钥
  -> AES-256-GCM 解密 refresh token
  -> 有 binding key：OAuthMultilogin sentinel 请求取得 DBSC challenge
     -> NCrypt 设备密钥签发 ES256 assertion
     -> X25519/HPKE 解密服务端 Cookie
     -> 响应为 google.com 登记 DBSC 会话时保存会话登记
  -> 没有 binding key：MultiBearer 头的 OAuthMultilogin 直接返回明文 Cookie
  -> 保存 Playwright storage state 结构与续签材料
```

Chrome 运行期间以排他锁打开 `Web Data`，程序把 `Web Data` 与 `Web Data-wal` 复制到临时目录后只读打开，读取后删除副本。`Local State.os_crypt.app_bound_encrypted_key` 使用 Base64 编码并带 `APPB` 前缀。

程序启动独立、隐藏的 Chrome 进程，密文与输出路径写在该进程自己的环境变量中，进程开始运行后立即加载内嵌 ABE helper，取得 32 字节主密钥；临时进程树由 Windows Job Object 管理。`token_service.encrypted_token` 使用 `v20 || nonce[12] || ciphertext+tag`，以该主密钥执行 AES-GCM 解密。

OAuthMultilogin 按账号是否设备绑定选择授权头：

| 账号 | 授权头 | Cookie 返回方式 |
| --- | --- | --- |
| 设备绑定 | `MultiOAuth` | 两次 assertion 后返回密文 |
| `token_service.binding_key` 为空 | `MultiBearer <refresh token>:<Gaia ID>` | 一次请求返回明文 |

`MultiOAuth` 的交换过程：

1. 第一次 assertion 为 `DBSC_CHALLENGE_IF_REQUIRED`；服务端要求设备挑战时响应提供 challenge，不要求时直接返回明文 Cookie
2. 第二次 assertion 的 JWT header 使用 `ES256` 与 `DEVICE_BOUND_SESSION_CREDENTIALS_ASSERTION`，payload 绑定 Google OAuth client、challenge、设备公钥 issuer 和临时 HPKE 公钥
3. 响应带 `token_binding_directed_response` 时使用 X25519、HKDF-SHA256 与 AES-128-GCM 解密 Cookie，未带该字段时按明文使用；服务端返回 `RETRY` 时最多尝试 3 次

Google 对部分账户强制设备绑定会话。OAuthMultilogin 响应的 `device_bound_session_info` 为 `GOOGLE_COM` 登记一个 DBSC 会话：

| 项 | 值 |
| --- | --- |
| `session_identifier` | `sidts_session` |
| `refresh_url` | `/RotateBoundCookies` |
| 绑定的 Cookie | `__Secure-1PSIDTS`、`__Secure-3PSIDTS`、`__Secure-1PSIDRTS`、`__Secure-3PSIDRTS` |

会话以同一把设备绑定密钥刷新：每次签发的 `__Secure-1PSIDRTS` 与 `__Secure-3PSIDRTS` 有效期为 600 秒（10 分钟），不刷新时会话在约 2 小时后失效。服务在 Worker 启动、普通 RPC、受保护 RPC、Live 建连与页面重新载入之前，以及常驻 Worker 运行期间每 30 秒在后台检查绑定 Cookie，最早到期的一项剩余不足 2 分钟时按 Chromium `RegistrationFetcher` 刷新：

1. `POST` 刷新地址并带 `Sec-Secure-Session-Id`，服务端返回 `403` 与 `Secure-Session-Challenge`
2. 以设备密钥签发 header 为 `{"alg":"ES256","typ":"dbsc+jwt"}`、payload 为 `{"jti":"<challenge>"}` 的 JWT，放入 `Secure-Session-Response` 重发
3. `200` 响应下发新的绑定 Cookie；新 Cookie 写回 `storage-state.json` 并写入账户当前 WAA Worker 的页面

- 刷新返回 3xx（`/sorry` 人机验证跳转除外）或 4xx（`429` 除外）时进入认证恢复；后台巡检遇到人机验证跳转退避 1 小时，遇到网络、代理、`429` 或 `5xx` 失败从 5 分钟起倍增退避（上限 30 分钟，含最多 20% 向下随机抖动），并在请求或后台刷新成功、Worker 或认证代际变化及移出热池后重置退避；请求路径上的瞬时或人机验证失败保持账户状态不变并换用其他账户
- DBSC 会话登记只来自 Chrome 导入，远程配对上传的状态没有这项登记

OAuthMultilogin 以该 Profile 的 Chrome 身份发出，请求头与 Chrome `GaiaAuthFetcher` 相同。

HTTP/2 下依次为 `content-length`、`authorization`、`content-type`、`sec-fetch-site: none`、`sec-fetch-mode: no-cors`、`sec-fetch-dest: empty`、`user-agent`、`accept-encoding: gzip, deflate, br, zstd`、`accept-language` 与 `priority: u=4, i`。

- `user-agent` 的主版本取 User Data 的 `Last Version`
- `accept-language` 取 Profile `Preferences` 的 `intl.accept_languages`，没有该项时取 `intl.selected_languages`；按 Chromium 的规则在带地区的语言后补主语言，并依次加 `q=0.9` 到 `q=0.1`
- 导入与续签都读取账户导入来源的 User Data 目录中当前的 Chrome 版本与该 Profile 的语言设置；来源没有记录目录时读取稳定版 Chrome 的默认目录

OAuthMultilogin 与 DBSC 刷新的 TLS 与 HTTP/2 形状同 Chrome 157：

- ClientHello 的扩展集合与 Chrome 相同，每条连接重新随机排列
- 签名算法以 GREASE 与 ML-DSA（`0x0904`–`0x0906`）开头
- trust_anchors 扩展带 Chrome 根证书库的信任锚 ID 列表
- ALPS、证书压缩、GREASE ECH 与 key share 同 Chrome
- HTTP/2 的 SETTINGS、WINDOW_UPDATE 与伪头顺序同 Chrome

请求按 Chrome 的优先级发出：

| 请求 | Chrome 优先级 | HEADERS 帧权重 | 请求头 |
| --- | --- | ---: | --- |
| OAuthMultilogin | IDLE | 110 | `priority: u=4, i` |
| 绑定 Cookie 仍有效时的 DBSC 刷新 | IDLE | 110 | `priority: u=4, i` |
| 绑定 Cookie 已缺少或到期时的 DBSC 刷新 | HIGHEST | 256 | `priority: u=0, i` |

DBSC 刷新请求头依次为 `content-length`、`sec-fetch-mode`、`sec-fetch-dest`、`sec-fetch-site`、`origin`、`sec-secure-session-id`、`secure-session-response`（带签名时）、`user-agent`、`accept-encoding`、`accept-language`、`cookie` 与 `priority`。

Chrome 导入状态保存在 `storage-state.json` 的 `aistudio2api` 扩展中，包括来源（浏览器、User Data 目录、Profile 与邮箱）、Gaia ID、refresh token、wrapped binding key 与 DBSC 会话登记。

#### 提前续签

从 Chrome 导入而没有 DBSC 会话登记的会话约 1 至 3 周后失效。服务每 30 秒在后台检查一次会话已签发多久，到时提前重新签发登录：

- 签发时间为 `SID` 的到期时间减 400 天，即签发时写入的有效期上限；检查只读取账户状态，不发请求
- 签发满 5 至 7 天（天数按账户 ID 错开）且账户空闲满 5 分钟时，以保存的 OAuth 材料重新签发一次；服务启动 5 分钟后开始，一次一个账户，两次至少相隔 5 分钟
- 续签失败时当前会话继续使用，24 小时后再试；Google 拒绝续签材料时账户行显示“登录快到期”，`AdminAccount` 带 `login_expiring: true`

#### 认证恢复

登录页跳转、签名 Cookie 失效、HTTP `401` 与协议 Code 16 进入同一认证恢复流程，覆盖 Worker 预热、按需启动、普通 RPC、受保护 RPC 与 Live 建连：

1. 服务优先在同一账户出口续签 Cookie
2. 保存的 OAuth 材料被拒绝时，从当前 Chrome 匹配原账户邮箱与 Gaia ID，更新来源材料
3. 有效 Cookie 提交后使动态头失效、关闭该账户 WAA runtime，并重放一次

没有 OAuth 材料的账户（Cookie 导入、外部 storage state 与隔离 Camoufox 登录的账户）只使用各自的登录材料，失效时按恢复失败处理。在账户页重新登录或重新导入后，认证扩展以新登录结果为准。

续签途中连接断开、没有回应或 5 秒内没有建好时，`OAuthMultilogin`、DBSC 刷新与 LSID 恢复换一条新连接重发一次，连不上代理时直接返回错误。

续签因网络、代理、Google 登录服务返回 `429` 或 `5xx`、账户正忙而没有完成时，账户状态不变，请求换用其他账户，错误为“登录已过期，续签没有完成”加真实原因。下一个请求再次续签；没有请求时服务自动重试，直到成功：

| 场景 | 重试间隔 |
| --- | --- |
| 自动启动生成服务失败 | 5 秒起倍增，最长 30 秒 |
| 启动后没有 Worker 就绪 | 每 5 秒检查一次网络，连通后重试；网络连通而仍然失败时间隔倍增，最长 30 秒 |
| 账户的模型目录读取失败 | 30 秒起倍增，最长 5 分钟；任一账户读取成功后，其余账户 30 秒内重试 |

Google 拒绝登录材料，或本机不能续签（例如在 Linux 上使用从 Chrome 导入的账户）时，服务以账户的指纹、出口与保存的 Cookie 打开 AI Studio 新对话页：

- 被转到 Google 登录页时，账户标为 `auth_required`，管理事件同步发布账户状态，后续调度使用其他合格账户
- 页面正常打开时，账户状态不变，只有该次请求失败或换号

认证恢复等待同账户的正常请求结束；并发失效复用一次提交结果。替换登录材料推进认证代际，旧请求的认证结果按代际和请求顺序写回；生成正常结束后确认认证有效。HTTP `403`、协议 Code 7 与 Drive `unauthorized_client` 保留模型权限或 Drive 授权含义。

#### storage-state.json 结构

`storage-state.json` 保留 Playwright 根字段和未知扩展字段，已定义形状如下。`wrapped_binding_key` 是 Go `[]byte` 的 Base64 JSON 字符串。

```json
{
  "cookies": [
    {
      "name": "<NAME>",
      "value": "<VALUE>",
      "domain": ".example.com",
      "path": "/",
      "expires": -1,
      "httpOnly": true,
      "secure": true,
      "sameSite": "Lax",
      "partitionKey": "<OPTIONAL>"
    }
  ],
  "origins": [
    {
      "origin": "https://example.com",
      "localStorage": [{"name": "<NAME>", "value": "<VALUE>"}]
    }
  ],
  "aistudio2api": {
    "source": {"browser": "chrome", "profile": "<PROFILE>", "email": "<EMAIL>"},
    "oauth": {
      "gaia_id": "<GAIA_ID>",
      "refresh_token": "<REFRESH_TOKEN>",
      "wrapped_binding_key": "<BASE64>"
    },
    "bound_session": {
      "id": "sidts_session",
      "refresh_url": "https://accounts.google.com/RotateBoundCookies",
      "credentials": ["__Secure-1PSIDTS", "__Secure-3PSIDTS", "__Secure-1PSIDRTS", "__Secure-3PSIDRTS"]
    }
  }
}
```

Cookie 的持久化与使用规则：

- `name`、`value`、`domain`、`path`、`expires`、`httpOnly`、`secure`、`sameSite` 与可选 `partitionKey` 原样持久化；`sameSite` 接受空值、`Lax`、`Strict` 或 `None`
- origin 必须包含 scheme 与 host
- 请求 Cookie 过滤过期项与不匹配的 Secure/domain/path 条目，按 path 长度降序、同长度按持久化顺序发送
- 普通 HTTP 响应的 `Set-Cookie` 按 name、domain、path 替换或删除未分区项；替换项留在原位置，新项排在末尾，同名分区项独立保留
- 浏览器恢复时按持久化顺序逐个写入 Cookie；`partitionKey` 映射到 BiDi `storageKey.sourceOrigin`，空值使用默认分区
- 浏览器导出的 Cookie 中，恢复时写入的项保持写入顺序，之后出现的项排在其后

### 账户持久状态

| 文件 | 内容 |
| --- | --- |
| `auth/<Google 邮箱>/account.json` | 邮箱、enabled、proxy、locale、timezone、auth_user |
| `auth/<Google 邮箱>/storage-state.json` | Cookie、localStorage 和可选 Chrome 续签材料 |
| `auth/<Google 邮箱>/camoufox-fingerprint.json` | 账户固定的 navigator、屏幕、字体、WebGL、语言、地区、时区配置与点击和粘贴的事件节奏 |
| `auth/<Google 邮箱>/runtime-state.json` | 账户权益、模型资格、冷却与 Drive/视频资源绑定 |
| `auth/<Google 邮箱>/pairing-renewal.json` | 远程配对上传签发的续签凭据 SHA-256 与最近一次配对续签时间 |
| `auth/<Google 邮箱>/camoufox-cache/` | 该账户 Camoufox 的 HTTP 磁盘缓存，运行中的 WAA Worker 独占 |
| `auth/.camoufox-startup-cache/<版本>-<BuildID>-<语言>/` | 各账户按 Camoufox 版本与界面语言共用的 Firefox 启动缓存 |
| `auth/.leases/<Google 邮箱>.lock` | 同一账户目录的跨进程占用锁 |
| `auth/.leases/<Google 邮箱>.runtime.lock` | 每次 `runtime-state.json` 读取、合并与写回的短事务锁 |
| `[用户缓存]/AIStudio2API/runtime-leases/<Google 邮箱>.lock` | 当前电脑上该邮箱的 WAA Worker 占用锁 |

Google 邮箱的小写形式同时作为账户目录、管理页面标识和日志来源。

新账户的 locale 与 timezone 未填写时按出口地理位置填写，已有账户保留原有的语言与时区：

1. 服务经账户出口（账户代理、代理池或全局代理，没有代理时直连）同时请求 `ipinfo.io/json`、`api.ipquery.io/?format=json`、`ipapi.co/json/`、`ipwho.is/`、`api.ip.sb/geoip`；前两个不在 CDN，有有效结果时优先采用，全部失败后才使用后三个的结果。取首个给出有效 IP、国家代码与 IANA 时区的结果，总时限 5 秒
2. 语言取该国 CLDR 最可能的语言与国家组合，例如 JP 为 ja-JP、TW 为 zh-TW、CH 为 de-CH
3. 各服务都没有给出有效结果时，未填写的项取本机的语言与时区（Windows 为当前用户的区域设置与系统时区，其他系统为 `LC_ALL`、`LC_MESSAGES`、`LANG` 与 `TZ`、`/etc/localtime`），写一条带失败原因的 WARN 日志，添加照常完成

查询请求只带默认请求头，不含账户信息。管理端账户页的出口 IP 区块用同一查询显示各出口的 IP 与国家，查询失败的出口以红色标出、悬停显示原因。

账户的出口与指纹：

- 初始化、WAA、MakerSuite、OAuth 续签和 Drive 使用账户固定代理
- locale 同时设置 navigator language、Accept-Language 与地区，timezone 设置浏览器时区
- 重新登录和 WAA runtime 复用同一账户指纹
- 同一电脑上的多个进程按邮箱共享 WAA runtime lease，调度器只为未被占用的邮箱创建 Worker

`runtime-state.json` 根字段为 `cooldowns`、`resources`、`model_access`、`benefit_tier`、`catalog_fingerprint`。各 map 的 value 形状：

| 根字段 | value |
| --- | --- |
| `cooldowns` | `{until,reason?}` |
| `model_access` | `{state,checked_at,reason?}` |
| `resources` | 下方的 resource value |

resource value 为 `{kind?,name?,mime?,size?,purpose?,created_at,video?:{model,seconds,size,file?,prompt?,completed_at?},alias?,sha256?,video_duration?,used_at?,display_name?,expires_at?}`，其中：

| 字段 | 含义 |
| --- | --- |
| `alias` | 上传时指定的公开文件 ID |
| `sha256` | 内容的 SHA-256 摘要（Base64） |
| `video_duration` | 视频时长（纳秒） |
| `used_at` | 内联附件最近被请求引用的时间 |
| `display_name` | 内联附件在请求中给出的文件名 |
| `expires_at` | 上传文件的到期时间 |

生成服务启动时与之后每 10 分钟删除各账户到期的资源：

| 资源 | 到期时间 |
| --- | --- |
| 上传文件 | `expires_at` 之后 |
| 内联附件 | 闲置 1 小时且没有进行中的请求引用之后 |
| 生成视频与其任务 | 自完成起 48 小时，没有完成的任务自创建起 48 小时 |
| Live 续接凭证 | 自最近一次发放起 24 小时 |
| 没有 `expires_at` 的 `drive-file` 请求临时文件 | 自上传起 48 小时 |

- 请求临时文件包括：purpose 为 `assistants`、没有摘要、名为 `inline-media-<序号>` 的内联附件；purpose 为 `assistants`、名为 `<任务 ID>-image-<序号>` 的 Omni 输入图片；没有摘要与别名、其他账户有更早上传的同名、同类型、同大小、同用途文件的跨账户副本
- Drive 中的文件先删除再解除绑定，Drive 返回 404 时按已删除处理，其他删除失败保留绑定、下一轮重试
- 没有空闲并发槽位的账户在下一轮回收
- 其余没有 `expires_at` 的上传文件长期保留

每次运行状态事务先取得 `auth/.leases/<账户>.runtime.lock`，每 25ms 尝试一次，直到锁释放；携带调用方 context（Go 取消上下文）的事务在调用方取消或 deadline 到达时结束等待。取得锁后重新读取当前磁盘值，只合并目标字段，以临时文件原子替换 `runtime-state.json`，再同步内存状态与资源归属。锁等待失败、读取失败、写回失败和 unlock 失败均返回原始错误链。

调度器按实时模型方法、capability、AccessModes 和账户权益选择候选，优先使用已经成功调用目标 scope（模型资格与冷却的状态记录范围）的预热账户，再按目标模型最近一次真实首事件耗时排序。常驻 Worker 优先覆盖可调用模型更多的账户。预热数量低于上限时提升待机账户，预热账户均忙时等待并发槽位，同条件的请求按到达先后取得账户。同账号 WAA proof 串行生成，已准备的 MakerSuite HTTP 请求并发执行；首个活动请求获取 `.leases/<邮箱>.lock`，最后一个释放。Drive file、视频任务与结果 file 始终使用创建账户。

### 账户权益

`GetAiStudioBenefitTier` 请求为 `[]`，响应 field 1 的枚举映射如下。`[]`、`[null]` 和 `[0]` 均表示 Free；响应存在后续字段时，权益仍由 field 1 决定。

| 值 | 权益 | RPC Header |
| ---: | --- | --- |
| 0 | Free | 无 |
| 1 | Pro | `X-AIStudio-G1-Tier: TIER1` |
| 2 | Ultra | `X-AIStudio-G1-Tier: TIER2` |
| 3 | Plus | 无 |

官网为 `GenerateContent`、`CountTokens`、Interaction、Code Assistant 与 `StreamExtractVideoFrames` 注入该 header。模型 field 83 描述访问方式：`1` 为付费 API key，`3` 为 Pro/Ultra 订阅，`4` 为 Ultra 订阅。

权益为 Pro 或 Ultra 且响应 field 3 为否时账户的订阅是试用订阅，field 3 为真或没有该字段时为付费订阅；Free 账户的 field 3 为否（`[null,null,0]`），Free 与 Plus 账户按各自的权益判断，不判试用。

模型 field 96 为真时该模型只对付费订阅开放：官网前端对试用订阅账户不按 field 83 的 `3`、`4` 放行这类模型，弹出“Unlock {model}”对话框（`{model} is available on a paid Google AI plan, or with a Gemini API key.`）。服务在试用订阅账户的目录中从这类模型的 field 83 去掉 `3` 与 `4`，调度不为这些模型选用该账户。

公开模型目录合并全部账户的实时 `ListModels` 记录；账户调度使用 AccessModes、BenefitTier 与成功调用历史选择具体账户。

### 条款同意

`GetLoggingContext` 请求为 `[]`。响应 field 6 存在且为否、field 7 存在时，官网要求账户同意条款：功能开关开启且 field 10 为空或 0 时进入 `/onboarding` 条款表单，否则弹出条款对话框。两处提交的 `AcceptTerms` 请求如下，成功响应为 `[]`：

| 字段 | 值 |
| ---: | --- |
| 1 | `"users/me"` |
| 3 | 日志上下文 field 7，为 0 时省略 |
| 4、5 | 邮件订阅，未勾选时省略 |
| 6 | `1` |
| 7 | 日志上下文 field 15，为 0 时省略 |
| 9 | 条款对话框为 `1`，onboarding 表单为 `5` |
| 11 | 条款版本，未设置时省略 |
| 12 | WAA proof，绑定内容为 `accept_terms <field 3> <field 7> <field 11> <field 9>`（省略的字段写 `0`）的十六进制 SHA-256 |

官网在 `AcceptTerms` 成功后不重新请求 `GetLoggingContext`，在页内改写日志上下文，同一页面此后请求的 `x-goog-ext-519733851-bin` 由改写后的值编码：field 6 置为真；请求带 field 7 时 field 14 置为真；field 10 为空或 0 时置为 field 7 的条款版本。扩展头 field 6 为 0 时 `GenerateContent` 返回 403 协议错误码 7。

`AcceptTerms` 返回约 0.5 s 后，官网在同一页面发出下列请求；前三条带写入 field 10 之前的扩展头，此后的请求带写入后的值：

| 请求 | 请求体 | 发出条件 |
| --- | --- | --- |
| `UpdateUserPreferences` | field 12 为 `1`，field mask `has_seen_g1_welcome_dialog` | 总是 |
| `ListImportedProjects` | `[]` | 总是 |
| `ListCloudProjects` | `[6]`（page size 6） | field 10 原为空或 0 |
| `ImportProjects` | `[[项目名...]]` | 上一条返回 1 到 5 个项目，导入全部；返回 6 个时不导入 |
| `ListCloudProjects` | `[null,null,null,1,null,[项目名]]` | `ListImportedProjects` 或 `ImportProjects` 返回后，列出其中尚未取得详情的已导入项目 |
| `ListCloudProjects` | `[null,null,null,1,null,[项目名],1]` | `ImportProjects` 返回了此前未导入的项目，与上一条同时发出 |
| `ListCloudApiKeys` | `[100,null,1,[已取得详情的已导入项目名],proof]`，proof 绑定项目名排序后以 `,` 连接的 SHA-256 | onboarding 表单提交，每次详情返回后；没有已取得详情的项目时不发 |
| `CreateCloudProject` | `[proof,"Default Gemini Project",1]`，proof 绑定空串的 SHA-256 | `ListImportedProjects` 为空 |
| `GenerateCloudApiKey` | `[项目 ID,proof,null,"Default Gemini API Key"]`，proof 直接以项目 ID 为摘要 | 新建项目成功 |

其中一条请求失败或响应无法解析时，官网不发出依赖它的请求：`ListImportedProjects` 失败时不新建项目，详情请求失败的项目不进入 `ListCloudApiKeys`。

详情中有项目的 field 4（结算信息）field 1 结算账户名非空且 field 2 状态不为 2、且日志上下文 field 1 为真时，官网把日志上下文 field 1 置为否、field 2 置为 `"B"`、field 11 置为 `3`，此后请求的扩展头随之改变。生成页载入时不列出云项目。onboarding 向导完成后单页跳转回进入 onboarding 前的地址。

服务在每个账户本进程的首次目录同步前读取 `GetLoggingContext`，需要同意时以不订阅邮件同意条款：SpiderMonkey 后端按 field 10 选择 field 9，经账户的 WAA 运行时发送带 proof 的 `AcceptTerms`，成功后在账户现有的全部页面上照官网改写日志上下文，并在账户主页面上于后台照上表发送随后的请求（新建项目成功后不发 `GenerateCloudApiKey`，返回 401 时不续签账户认证）、改写结算字段；Camoufox 后端像用户一样在页面上完成，onboarding 向导依次点 Get started、Skip、勾选同意条款与 Continue，条款对话框勾选同意条款后提交，由页面应用发送 `AcceptTerms` 并更新自己的日志上下文。成功后本进程内不再读取，失败时本次目录同步失败，下次同步重新读取。

### Google AI 方案欢迎对话框

Google AI 方案账户的 `GetUserPreferences` field 12 不为真时，官网弹出欢迎对话框 `ms-g1-welcome-dialog`，页面载入几秒后才打开，打开时遮挡 Run 按钮。点击 Continue 后官网发送 `UpdateUserPreferences`，field 12 为真，field mask 为 `has_seen_g1_welcome_dialog`。

Camoufox 后端在页面载入后、每次运行开始时与等待 Run 按钮可点时关闭该对话框。

### 首次使用确认框

官网用同一个对话框 `ms-copyright-acknowledgement-dialog` 要求账户在第一次使用下列功能前确认，对应的 `GetUserPreferences` 字段为空时弹出：

| 场景 | 字段 | field mask |
| --- | --- | --- |
| 上传素材 | 2 | `uploading_media_disclaimer_ack` |
| 开始 Live 会话 | 3 | `live_api_disclaimer_ack` |
| 对名称以 `models/gemini-robotics` 开头的模型点击 Run | 4 | `robotics_model_disclaimer_ack` |

点击 Acknowledge 后官网发送 `UpdateUserPreferences`，对应字段为确认时刻的 Timestamp，并继续原来的操作；确认保存在账户上，换浏览器或设备不再弹出。

服务处理方式：

- Live 与 Robotics Streaming：连接前读取 `GetUserPreferences`，未确认时发送 `UpdateUserPreferences`
- Robotics 模型的 GenerateContent：Camoufox 后端点击对话框的 Acknowledge，页面继续本次运行；SpiderMonkey 后端在第一次运行时发送相同的 `UpdateUserPreferences`，不等待响应
- 上传素材：SpiderMonkey 后端在上传附件前发送相同的 `UpdateUserPreferences`

### 地区或账户不受支持

官网启动时 `GetLoggingContext` 返回 HTTP 403、错误体 `[7,"Region not supported."]` 或 `[7,"Account not supported."]` 时，页面跳转到 `https://aistudio.google.com/docs/available-regions`。

服务对任一 RPC 的这两种错误报告 AI Studio 不支持当前出口地区或账户，错误文字附上游原文、该跳转页与处理方法（为该账户或全局代理换用支持地区的出口）：

- 目录同步失败时账户状态显示该原因，已有目录的账户同样显示
- SpiderMonkey Worker 启动时读取 `GetLoggingContext` 得到该错误即失败
- Camoufox Worker 订阅页面导航事件，页面开始导航到 `available-regions` 页后，后续页面操作立即以该原因失败
- 生成请求返回 HTTP 400、错误体 `[9,"User location is not supported for the API use."]` 时同样报告出口地区不受支持
- 生成请求以出口地区不受支持失败时，该账户的全部模型进入“地区不支持”冷却（依次为 1、5、15、30、60 分钟），请求在客户端收到内容之前换到其他账户；没有其他账户与冷却期间的请求返回 403

## 3. WAA challenge、官方 VM 与 fresh proof

受保护请求使用以下链路：

```text
Waa/Create
  -> decode challenge
  -> load interpreter by current hash
  -> initialize official VM lifecycle
  -> SHA-256(binding prompt) as lowercase hex
  -> snapshot({TYb:{content:<DIGEST>}})
  -> write fresh proof into request
  -> send protected MakerSuite RPC
```

两种 WAA 后端的运行方式：

- `WAA_BACKEND=camoufox` 时官方 VM 运行在账户固定指纹的 Camoufox 页面，受保护请求由页面 `XMLHttpRequest` 发送
- 最后一轮是带文本的 user 轮次的 `GenerateContent` 首轮由页面应用在输入框写入该轮文本并点击 Run 时发出（与页面上一轮的对话相同时点击 Rerun），proof 由页面应用以服务给出的 binding 摘要生成，发送时正文换成服务编码的请求正文，自动续写的后续轮次沿用页面写入首轮的 proof 直接发送
- `WAA_BACKEND=spidermonkey` 时 VM 运行在服务进程内的 SpiderMonkey 与 Firefox 形状宿主中，受保护请求由 Go HTTP 以 Firefox 159 网络形状发送

`Waa/Create` 请求是 JSON+protobuf 数组。Worker 启动时只带 request key，VM 刷新时追加当前 interpreter hash 与上一 VM 的无绑定 snapshot：

```json
["lmnUSbltwc5ULv48iKLX"]
["lmnUSbltwc5ULv48iKLX", "<INTERPRETER_HASH>", "<PREVIOUS_SNAPSHOT>"]
```

响应外层索引 `1` 是 Base64 challenge，解码后每个字节加 `97`，得到 message ID、interpreter、program、全局函数名与 client experiments 状态。interpreter 按 hash 缓存，VM 刷新的响应不带 interpreter 与其地址，沿用同 hash 已载入的 interpreter；摘要为 SHA-256 的 Base64URL 无 padding 编码；program 属于当前 Create 生命周期，proof 绑定当前 prompt 摘要与 VM 内部状态，每个请求生成新的 proof。

snapshot 的底层输入是四槽数组，首槽承载 binding：

```javascript
[{content: sha256(bindingPrompt)}, undefined, undefined, undefined]
```

返回值是 `!` 开头的 proof，写入原请求的以下槽位，其他槽位保持不变：

- `GenerateContent`、`CreateInteractionStream`、`CreateInteraction`、`GetInteractionStream` 与 `GetInteraction`：field 5
- Build 代理：field 3
- Build 写代码助手：`StreamRunAgentTask` 写入 field 4（binding 为 `<appletId> <文本或附件连接>`），`CodeAssistantOffline` 写入 field 2
- Bidi 的每个客户端 wire：field 6

GenerateContent 按 contents 和 parts 原顺序以单个空格连接。

`Waa/Ping` 请求和成功响应：

```json
["lmnUSbltwc5ULv48iKLX", "<BOTGUARD_RESPONSE>"]
[]
```

field 1 是 `request_key`，field 2 是 `botguard_response`。正确 proof、损坏 proof、省略 field 2、错误 request key 与无账户认证均可返回 HTTP 200 和 `[]`。Ping 成功表示 WAA RPC、API consumer identity 与字段类型可达；Worker VM、snapshot proof、binding、账户会话、模型资格和 GenerateContent 接受状态由实际受保护业务 RPC 判定。

生成服务启动时按配置的常驻数与启动并发数预热账户 WAA Worker。一个账户 Worker 为该账户的所有普通生成模型提供 proof，业务模型切换直接复用当前 Worker；同一账户的 snapshot 串行执行。

## 4. ListModels、CountTokens 与 GenerateContent 请求

### ListModels

请求正文：

```json
[]
```

响应根形状为 `[[<MODEL_ROW>, ...]]`。模型列表位于 field 1，后续根字段不改变模型目录。模型行字段：

| JSON 索引 | protobuf field | 内容 |
| ---: | ---: | --- |
| 0 | 1 | `models/<MODEL_ID>` |
| 2 | 3 | 版本 |
| 3 | 4 | 显示名称 |
| 4 | 5 | 描述 |
| 5 | 6 | 输入 token 上限 |
| 6 | 7 | 输出 token 上限 |
| 7 | 8 | 支持的方法 |
| 8 | 9 | 默认 temperature |
| 9 | 10 | 默认 topP |
| 10 | 11 | 默认 topK |
| 22 | 23 | 模型阶段码：`1` UNSTABLE_EXPERIMENTAL、`2` EXPERIMENTAL、`3` PREVIEW、`4` STABLE、`5` LEGACY、`6` DEPRECATED、`7` RETIRED |
| 56 | 57 | 模型别名 |
| 64 | 65 | 主能力码 |
| 65 | 66 | Live voice 列表 |
| 66 | 67 | TTS voice 列表 |
| 67 | 68 | 实时翻译与实时转录的语言列表，每行 `[语言代码, 显示名]` |
| 68 | 69 | 离线转录模型（如 `gemini-transcribe-1`）的语言列表，每行 `[语言代码, 显示名]` |
| 70 | 71 | 视频配置 |
| 71 | 72 | thinking 默认配置 |
| 74 | 75 | 次能力码 |
| 75 | 76 | 图片宽高比码 |
| 76 | 77 | 图片输出分辨率码 |
| 77 | 78 | Paid 标记，值 `2` 时显示 Paid |
| 78 | 79 | Interaction 配置：索引 2 为后台任务，索引 3 类型 `1` 为 agent、`2` 为模型 |
| 81 | 82 | 官网新建对话时默认开启的设置与工具的能力码 |
| 82 | 83 | 模型访问方式 |
| 88 | 89 | Live 默认设置 `[默认 voice, null, null, 用途列表]` |

能力码映射：

| 码 | 能力 | 码 | 能力 |
| ---: | --- | ---: | --- |
| 1 | chat model | 9 | code execution |
| 10 | function declarations | 12 | Google Search |
| 13 | URL Context | 20 | video route |
| 21 | image route | 25 | thinking |
| 26 | live route | 35 | thinking budget |
| 37 | speech route | 43 | media resolution |
| 47 | aspect ratio | 49 | output resolution |
| 52 | thinking level | 53 | music route |
| 54 | image search | 58 | Google Maps |
| 59 | private Interaction route | 85 | TTS 分段说话人 |
| 69 | Agentic 视频理解 | | |
| 46 | Live 实时翻译 | 48 | Build 写代码助手可选 |
| 93 | 语音库中的声音 | 95 | 没有 SDK 示例代码 |
| 99 | 全双工 Live | 104 | 按提示词设计的声音 |
| 105 | 复刻的声音 | 108 | 按附件设置媒体分辨率 |
| 28 | 安全设置 | 31 | Live Google Search |
| 45 | 一次提示中多个 YouTube 视频 | 50 | 官网固定开启 Google Search |
| 55 | 只输出图片 | 57 | Live 没有文字输入 |
| 60 | Deep Research 可视化 | 61 | Deep Research 协作规划 |
| 63 | 停止序列 | 66 | Live 麦克风输入 |
| 67 | Live 摄像头输入 | 68 | Live 屏幕共享输入 |
| 78 | Live 逐段显示转录 | 83 | 可作 agent 的底层模型 |
| 92 | 实时世界模型 | 103 | 放大回答中的图片 |
| 107 | 视频处理方式 AUTO | 110 | 按附件截取文档、电子表格与音频 |

能力码 30、71、86、87、94、98、109 不影响官网前端发出的请求。

未知能力码按原值保留为 `capability_code_<N>` 或 `secondary_capability_code_<N>`。

公开模型对象为已知主能力码增加以下语义键：

| 码 | capability 键 | 码 | capability 键 |
| ---: | --- | ---: | --- |
| 1 | `chat_model` | 9 | `code_execution` |
| 10 | `function_declarations` | 12 | `google_search` |
| 13 | `browse` | 20 | `video_route` |
| 21 | `image_route` | 25 | `thinking` |
| 26 | `live_route` | 35 | `thinking_budget` |
| 37 | `speech_route` | 43 | `media_resolution` |
| 47 | `aspect_ratio` | 49 | `output_resolution` |
| 52 | `thinking_level` | 53 | `music_route` |
| 54 | `image_search` | 58 | `google_maps` |
| 59 | `thinking_summaries` | 74 | `transcription_word_timestamps` |
| 69 | `agentic_video` | | |
| 76 | `transcription_language_codes` | 77 | `transcription_output` |
| 80 | `transcription_speaker_labels` | 81 | `transcription_custom_vocabulary` |
| 84 | `transcription_smart` | 85 | `speech_metadata` |
| 46 | `speech_translation` | 48 | `code_assistant` |

能力码的键：

- 每个主能力码都保留为 `capability_code_<N>`，同时为上表中的已知码增加语义键
- 次能力码保留为 `secondary_capability_code_<N>`；field 82 中默认开启的码保留为 `default_capability_code_<N>`
- field 79 的 kind 为 `1`（agent）或 `2`（模型）时带 `interactions_api`，按官网 `_.Ol`、`_.Pl`、`Rl`、`_.Sl` 换算为 `interaction_agent` / `interaction_model` 与 `interaction_stream`（非后台） / `interaction_task`（后台）；其余未知 kind 走 `GenerateContent`
- 带能力码 `37`（`speech_route`）且 methods 含 `generateContent` 的语音模型，field 79 标为非后台的模型目标时仍走 `GenerateContent`，与官网语音页一致；音色、双人对话与朗读风格的写法见「Nano、TTS 与 Lyria」
- 账户页面启动数据 TSDtV 的标志 `45898955` 列出模型名（如 `models/gemini-nano-banana-3`）时，名单中没有 field 79 的模型按官网前端 `_.oFb` 补上 kind 为 `2` 的 InteractionConfig，background 取标志 `45898956`；页面没有这份名单的账户上这些模型走 `GenerateContent`

Live 模型的设置由主能力码决定：

| 主能力码 | 设置 |
| ---: | --- |
| 39 | `enable_affective_dialog` |
| 40 | `proactive_audio` |
| 72 | `proactive_video` |
| 100 | 会话中更新系统指令 |
| 101 | 会话中更新工具 |
| 46 与 56 都没有 | `turn_coverage` |

- 模型没有对应能力码时，带上该设置或发送对应的会话中更新返回参数错误
- 默认 voice 取 field 89 的第一项，没有时对话模型取 Live voice 列表的第一个，实时翻译模型不选 voice

图片与视频选项使用枚举码：

| 类型 | 码值映射 |
| --- | --- |
| 图片/视频宽高比 | `1=1:1`、`2=9:16`、`3=16:9`、`4=3:4`、`5=4:3`、`6=3:2`、`7=2:3`、`8=5:4`、`9=4:5`、`10=21:9`、`11=9:21`、`12=1:4`、`13=4:1`、`14=1:8`、`15=8:1` |
| 图片分辨率 | `1=1K`、`2=2K`、`3=4K`、`4=512` |
| 视频时长 | `1=5s`、`2=6s`、`3=7s`、`4=8s`、`5=4s` |
| 视频分辨率 | `1=720p`、`2=1080p`、`3=4k`、`4=368p`、`5=360p` |

视频模型 field 71 的宽高比、时长和分辨率分别位于子索引 `4`、`5`、`9`；子索引 `7` 含 `3` 而子索引 `9` 为空时，分辨率为官网默认的 `720p`、`1080p`、`4k`。子索引 `7` 含 `4` 时模型接受起始帧与尾帧，含 `5` 时接受参考图，公开为 `video_inputs` 的 `frames` 与 `reference_images`。TTS field 67 是 repeated voice row，每行索引 `0` 为 voice name。thinking field 72 的默认 level 位于子索引 `5`。

field 57 alias 可以是 `["models/<ALIAS>"]`，也可以是 repeated row；row 形状时取每行索引 `0` 并移除 `models/` 前缀。

公开 `capability_options` 的键全集为 `aliases`、`voices`、`image_aspect_ratios`、`image_output_resolutions`、`video_aspect_ratios`、`video_durations_seconds`、`video_output_resolutions`、`video_inputs`、`video_duration_range`、`video_frame_rates` 和 `video_tasks`；没有值的键省略。

Omni 模型的视频选项：

| 目录位置 | 公开键 | 取值 |
| --- | --- | --- |
| field 71 子索引 `10` | `video_duration_range` | 时长滑块的下限、上限、步长与默认值，公开为 `min=`、`max=`、`step=`、`default=` 四项 |
| field 71 子索引 `11` | `video_frame_rates` | 帧率，`1` 公开为 `24fps` |
| field 85 | `video_tasks` | `1`–`5` 公开为 `text_to_video`、`image_to_video`、`reference_to_video`、`edit`、`extend` |

- 各键的取值保持上游目录的顺序，多个账户的目录合并时按首次出现的顺序去重
- API 试用页以 `video_output_resolutions` 的第一项为 Omni 的默认分辨率

### CountTokens

纯文本且无 system：

```json
["models/<MODEL_ID>", [<CONTENT>, ...]]
```

含 system、inline data、外部媒体或 Drive file：

```json
["models/<MODEL_ID>", null, ["models/<MODEL_ID>", [<CONTENT>, ...], null, null, null, <SYSTEM>]]
```

请求形状选择：

| 条件 | 根结构 | GenerateContent 子消息位置 |
| --- | --- | --- |
| 纯文本 contents | `[model, contents]` | — |
| system instruction | `[model, null, generate]` | `$[2][5]` |
| function / Google tools | `[model, null, generate]` | `$[2][6]` |
| media resolution | `[model, null, generate]` | `$[2][3][17]` |
| inline data、external media、Drive、function call/result、code result | `[model, null, generate]` | `$[2][1]` |

响应为 `[totalTokens, system, [content, ...], [tool, ...], null, [[modality, tokenCount], ...]]`。

`system` 与每个 `content` 为 `[[partTokens...], roleTokens]`，没有系统指令时 `system` 为 `[]`；每个 `tool` 为 `[[functionDeclarationTokens...]]`，不含函数声明的工具为 `[]`。

请求中的系统指令带 user 角色，上游把它的角色 token 计入 `totalTokens` 与 TEXT 模态；Gemini API 的系统指令没有角色，服务从这两处减去系统指令的角色 token 数。

计数请求的媒体设置与生成请求相同。Playground 目录没有、Build 目录列出 `countTokens` 的模型经 Build 通道 `ProxyUnaryCall` 发送 `POST /v1beta/models/<MODEL_ID>:countTokens`。

Build 计数的请求体为 `{"generateContentRequest":{model,contents,systemInstruction?,tools?,generationConfig?:{mediaResolution}}}`，响应为 `{totalTokens,systemInstructionsTokens,contentTokens,toolTokens?,promptTokensDetails}`。

包含 system 与函数声明的完整计数请求：

```json
[
  "models/gemini-3.6-flash",
  null,
  [
    "models/gemini-3.6-flash",
    [
      [
        [[null, "调用 ping 检查服务"]],
        "user"
      ]
    ],
    null,
    null,
    null,
    [
      [[null, "你是诊断助手"]],
      "user"
    ],
    [
      [null, [["ping", "检查服务"]]]
    ]
  ]
]
```

响应为单元素数组：

```text
[<INPUT_TOKEN_COUNT>]
```

索引 `0` 是权威输入 token 数。其他槽按不透明协议字段保留。

### Content、Part 与 system

Content 形状：

```json
[[<PART>, ...], "user|model"]
```

带 finish reason 的模型完成帧可以使用 `[null,"model"]`，该帧只提供终止状态与 usage。

客户端 tool result 使用 `user` role。Part 字段：

| JSON 索引 | protobuf field | 内容 |
| ---: | ---: | --- |
| 1 | 2 | 文本 |
| 2 | 3 | inline data `[mime, base64]` |
| 5 | 6 | Drive file `[fileId]` |
| 6 | 7 | 外部媒体 `[mime, url]` |
| 7 | 8 | executable code `[languageCode, code]` |
| 8 | 9 | code execution result `[outcomeCode, output]` |
| 10 | 11 | function call `[name, Struct, callId?]` |
| 11 | 12 | function result `[name, Struct, callId?]` |
| 12 | 13 | thought boolean |
| 14 | 15 | thought signature |
| 15 | 16 | 视频静态处理元数据 `[startOffset?, endOffset?, fps?]`；offset 为 `[seconds,nanos?]` |
| 17 | 18 | 上传附件 `[mime, 上传路径, 文件名, 字节数]`，字节数为十进制字符串；用于 Build 写代码助手，见 [Build 通道](build.md#附件上传) |
| 19 | 20 | 附件分辨率 `[<档位>]`：`1` LOW、`2` MEDIUM、`3` HIGH、`4` ULTRA_HIGH |
| 22 | 23 | transcription metadata `[text, speaker?, timestamp spans?]` |
| 25 | 26 | 服务端媒体处理调用 `[13, name?, Struct?, callId?]` |
| 26 | 27 | 服务端媒体处理结果 `[13, name?, Struct?, callId?]` |
| 39 | 40 | 视频处理模式：`1` STATIC、`2` AGENTIC、`3` AUTO |
| 44 | 45 | 文档元数据 `[startPage?, endPage?, [<内容层>...]?]`，内容层 `1` PAGE_IMAGE、`2` PAGE_TEXT |
| 45 | 46 | 电子表格元数据 `[visibleCells?, sheetIndex?, [<内容层>...]?]`，内容层 `1` DATA、`2` FORMULAS、`3` VISUAL |
| 46 | 47 | 音频元数据 `[startOffset?, endOffset?]`，offset 与 field 16 相同 |

媒体设置与模型能力码的关系：

| 字段 | 能力码 | 模型没有该能力码时 |
| --- | ---: | --- |
| field 20 | 108 | 上游返回 400，服务改用全部附件共同的分辨率作请求级分辨率 |
| field 40 取 `3` | 107 | 上游返回 400，服务省略该字段，按模型默认方式处理 |
| field 45、47 | 110 | 上游接受 |
| field 46 | 无 | 全部模型接受 |

field 26 与 27 是服务端工具调用与结果 `[toolType?, name?, Struct?, callId?]`，`toolType` 为 MCP=`1`（Gemini API 名 `CUSTOM`）、Google Search=`2`、URL Context=`3`、Google Maps=`8`、媒体处理=`13`；MCP 结果的 `toolType` 为空。外部媒体 `[mime, url, null, null, null, displayName?]` 的第 6 项为附件文件名。

system instruction 每个文本分段一个 Part：

```json
[[[null, "<SYSTEM_TEXT_1>"], [null, "<SYSTEM_TEXT_2>"]], "user"]
```

### GenerateContent

根消息字段：

| JSON 索引 | protobuf field | 内容 |
| ---: | ---: | --- |
| 0 | 1 | `models/<MODEL_ID>` |
| 1 | 2 | contents |
| 2 | 3 | safety settings |
| 3 | 4 | generation config |
| 4 | 5 | fresh WAA proof |
| 5 | 6 | system instruction |
| 6 | 7 | tools |
| 10 | 11 | 固定值 `1`，自动续写模型省略 |
| 11 | 12 | 历史中最后一个模型轮的 turnToken |
| 13 | 14 | tool config `[[<[lat,lng]?>, <languageCode?>, <TIMEZONE>], null, <includeServerSideToolInvocations?>]` |
| 14 | 15 | 用户 Cloud API key，免费网页链保持 `null` |
| 16 | 17 | 自动续写轮的续写 token |

数组遵循 JSPB 编码，省略末尾空项（最短 5 项至 field 5 WAA proof），中间空位保留为 `null`。

safety settings：

```json
[
  [null, null, 7, 5],
  [null, null, 8, 5],
  [null, null, 9, 5],
  [null, null, 10, 5]
]
```

每项为 `[null, null, 类别, 阈值]`，编号与 Gemini API 枚举相同：

| 类别 | 编号 | 阈值 | 编号 |
| --- | ---: | --- | ---: |
| `HARM_CATEGORY_HARASSMENT` | 7 | `BLOCK_LOW_AND_ABOVE` | 1 |
| `HATE_SPEECH` | 8 | `BLOCK_MEDIUM_AND_ABOVE` | 2 |
| `SEXUALLY_EXPLICIT` | 9 | `BLOCK_ONLY_HIGH` | 3 |
| `DANGEROUS_CONTENT` | 10 | `BLOCK_NONE` | 4 |
| `CIVIC_INTEGRITY` | 11 | `OFF` | 5 |

- 非图片模型默认发送上面 7–10 四类 `OFF`，Gemini 协议请求中的类别按名称覆盖或追加
- 图片模型只发送请求中的类别，没有时为 `null`
- Playground 没有 `HARM_CATEGORY_JAILBREAK` 的编号，含该类别的请求经 Build 通道发送
- 上游对 `HARM_CATEGORY_UNSPECIFIED`（0）与 `DEROGATORY` 至 `DANGEROUS`（1–6）返回 400；服务在发送前移除这些类别与 `HARM_CATEGORY_IMAGE_*`
- 其他未知名称在发送前返回 400 并列出可用类别；未知阈值同样在发送前返回 400

generation config 字段：

| JSON 索引 | protobuf field | 内容 |
| ---: | ---: | --- |
| 1 | 2 | stop sequences |
| 3 | 4 | max output tokens |
| 4 | 5 | temperature |
| 5 | 6 | topP |
| 6 | 7 | topK |
| 7 | 8 | response MIME type |
| 8 | 9 | response schema |
| 13 | 14 | 固定值 `1` |
| 45 | 46 | 自动续写模型为 `1` |
| 14 | 15 | response modalities：TEXT=`1`、IMAGE=`2`、AUDIO=`3` |
| 15 | 16 | speech config |
| 16 | 17 | thinking config `[1, budget?, null, level]` |
| 17 | 18 | media resolution：LOW=`1`、MEDIUM=`2`、HIGH=`3`、ULTRA_HIGH=`4` |
| 18 | 19 | seed |
| 26 | 27 | image config `[aspectRatio?, imageSize?]` |
| 31 | 32 | transcription config |

生成参数校验：

| 参数 | 默认来源 | 有效值 |
| --- | --- | --- |
| max output | ListModels field 7，自动续写模型为 `inputTokenLimit` | `1..model.outputTokenLimit`，自动续写模型为 `1..model.inputTokenLimit` |
| temperature | ListModels field 9 | `0..2`，超过 2 时取 2，负数按没有设置处理 |
| topP | ListModels field 10 | `0..1`，超过 1 时取 1，负数按没有设置处理 |
| topK | ListModels field 11 | 正整数，0 与负数按没有设置处理 |
| thinking level | ListModels field 72 | Low=`1`、Medium=`2`、High=`3`、Minimal=`4` |
| thinking budget | 请求值 | 模型能力码包含 thinking budget |

- max output 大于模型上限时按上限发送

`reasoning_effort` / `thinkingLevel` / Anthropic `output_config.effort` 接受 `none`、`minimal`、`low`、`medium`、`high`、`xhigh`、`extra_high`、`max`：

- `xhigh`、`extra_high` 与 `max` 对应官网的 Extra High 档位（目录中写作 `EXTRA_HIGH`）；模型没有这一档时按 `high` 处理，Interactions 通道按 `high` 处理
- `THINKING_LEVEL_UNSPECIFIED` 视为未设置
- `none` 在只支持 thinking budget 的模型使用预算 0，在支持 thinking level 的模型使用最低可用 level
- 模型只有 thinking level 能力时，显式 budget 按 0、1024、8192 以内与更大预算分别退化为 minimal、low、medium、high
- 没有 thinking level 能力的模型忽略其余 effort；两类能力都缺少时同时忽略 budget

生成与计数请求的模型名可以带思考后缀 `<模型 ID>(<值>)`，例如 `gemini-4-neon(low)`、`gemini-2.5-pro(16384)`：

- 值不区分大小写：`none`、`minimal`、`low`、`medium`、`high`、`xhigh`、`extra_high`、`max` 作为思考强度，非负整数作为思考预算，`auto` 与 `-1` 使用模型默认思考设置，其他值返回 400
- 后缀覆盖请求体中的思考强度与预算，去掉后缀的模型 ID 用于调度、请求日志与用量统计
- Claude Code 1M 上下文模式加在模型名末尾的 `[1m]`（不区分大小写）在完整模型名不是 `MODEL_MAPPING` 别名时去掉，例如 `gemini-4-neon(low)[1m]` 按 `gemini-4-neon(low)` 处理

能力码 48 的模型在目录中另有 `<模型 ID>-build` 条目，经 Build 写代码助手生成，思考后缀写在 `-build` 之后，例如 `gemini-3.8-flash-build(low)`；`BUILD_CHAT_MODELS` 为 `true` 时公开；条目定义、请求与流格式见 [Build 通道](build.md)。

模型名等于 `MODEL_MAPPING` 中的别名（可带 `models/` 前缀）时，生成、计数、embedding、Live、视频与转录请求先换成映射的模型名，再解析思考后缀，映射目标可以带后缀，例如 `fast:gemini-4-neon(low)`；别名本身带后缀时以该后缀替换目标自带的后缀，例如 `fast(high)` 按 `gemini-4-neon(high)` 处理。同一别名写了多次时以第一项为准，映射只替换一次。`/v1/models` 与 `/v1beta/models` 在目录之后列出目标在目录中的别名，字段取自目标模型；与目录 ID 同名的别名替换该条目。

`HIDE_MODELS` 列出的模型不出现在 `/v1/models` 与 `/v1beta/models`，目标为这些模型的别名同样不列出；生成、计数、embedding、Live、视频与转录请求的模型名换成映射目标并去掉思考后缀与 `models/` 前缀后命中隐藏模型时返回 404 `Model <模型> is hidden in settings`；`-build` 模型在 `BUILD_CHAT_MODELS` 关闭时同样不列出，请求返回 404 `Build chat model <模型> is turned off in settings`。

response modalities：

`wire` 指发送给上游的原始数组字段。

| 输出 | wire | 默认路由 |
| --- | --- | --- |
| text | `[1]` | chat |
| image | `[2]` | image route |
| image + text | `[2,1]` | 显式组合请求 |
| audio | `[3]` | speech / music route |

AUDIO 采用独立输出模态，与其他模态同时请求时按模型能力取交集。JSON Schema type code 为 string=`1`、number=`2`、integer=`3`、boolean=`4`、array=`5`、object=`6`；schema 支持 format、description、nullable、enum、items、properties、required 和 field 23 `propertyOrdering`。

以下最小组合请求包含 system、文本、函数声明、generation config、WAA proof 与账户时区。连续空槽保持在同行，字段含义查上表：

```json
[
  "models/gemini-3.6-flash",
  [
    [
      [[null, "调用 ping 检查服务"]],
      "user"
    ]
  ],
  [
    [null, null, 7, 5],
    [null, null, 8, 5],
    [null, null, 9, 5],
    [null, null, 10, 5]
  ],
  [null, null, null, 512, 0.2, 0.95, 40, null, null, null, null, null, null, 1],
  "!WAA_PROOF",
  [
    [[null, "你是诊断助手"]],
    "user"
  ],
  [
    [null, [["ping", "检查服务"]]]
  ],
  null,
  null,
  null,
  1,
  null,
  null,
  [[null, null, "Asia/Taipei"]]
]
```

## 5. 增量流、思考、usage、来源与错误

`GenerateContent` 返回持续增长的 JSON+protobuf 根数组，根索引 `0` 是 repeated frames。帧结构：

| 路径 | 内容 |
| --- | --- |
| `$[0][frame][0]` | candidates |
| `$[0][frame][0][0][0]` | candidate content |
| `$[0][frame][0][0][1]` | finish reason code |
| `$[0][frame][0][0][6]` | citations |
| `$[0][frame][0][0][7]` | grounding metadata |
| `$[0][frame][2]` | usage |
| `$[0][frame][4]` | 生成标记 `[id, 序号]`，同一流交错多条生成时出现 |
| `$[0][frame][7]` | turnToken |
| `$[0][frame][3]` 且 frame 0 为空 | interaction metadata |

传输与解码：

- 传输正文是一个 JSON 根值，网络 chunk 提供字节；解码器在 `$[0]` 中每出现一个完整 repeated frame 时立即消费该 frame
- 每个内容帧包含一个 candidate，candidate content 为 `[[parts...], "model"]`
- 完成帧可以同时携带最后一组 Part、usage、turnToken 和 finish reason，根数组解析完成后结束读取
- 出错时根索引 `1` 为流尾 google.rpc 状态 `[code, message, details]`；code 不为 0 时按 [Build 通道](build.md) 的流尾状态表换算 HTTP 状态，以该上游错误结束回复
- turnToken 为 `v1_` 加 Base64 protobuf，field 2 为该响应的 responseId，同一响应的各帧相同；服务以该 responseId 作为 Gemini 输出的 `responseId`

上游有时在同一个流中交错发出两条独立生成：

- 流首帧 frame 0 为空、索引 `5` 为 `[id, 0]`
- 每条生成的内容帧在索引 `4` 带各自的生成标记，并有各自的 usage、finish reason 与 turnToken
- 流尾为每条生成各一个 frame 0 为空、索引 `4` 为生成标记的帧
- 服务只保留第一条出现内容帧的生成，丢弃其他生成标记的帧

从 `$[0]` 提取出的文本帧：

```json
[
  [
    [
      [
        [[null, "42"]],
        "model"
      ]
    ]
  ]
]
```

随后到达的完成帧包含 `finish=1`、usage 和 turnToken：

```json
[
  [[null, 1]],
  null,
  [27, 1, 28, null, null, null, null, 0, null, 0],
  null,
  null,
  null,
  null,
  "v1_TURN_TOKEN"
]
```

高频路径速查：

| 结构 | JSONPath | 内容 |
| --- | --- | --- |
| GenerateContent | `$[0]` | model |
| GenerateContent | `$[1]` | contents |
| GenerateContent | `$[3]` | generation config |
| GenerateContent | `$[4]` | WAA proof |
| GenerateContent | `$[5]` | system instruction |
| GenerateContent | `$[6]` | tools |
| GenerateContent | `$[13][0][2]` | timezone |
| response root | `$[0][frame]` | repeated frame |
| candidate content | `$[0][frame][0][0][0]` | `[[parts], "model"]` |
| candidate finish | `$[0][frame][0][0][1]` | finish reason code |
| candidate finish message | `$[0][frame][0][0][3]` | finish message |
| Part text | `...parts[part][1]` | text |
| Part inline data | `...parts[part][2]` | `[mime, base64]` |
| Part function call | `...parts[part][10]` | `[name, Struct, callId?]` |
| Part thought | `...parts[part][12]` | boolean |
| Part signature | `...parts[part][14]` | signature |
| frame usage | `$[0][frame][2]` | usage array |
| frame turnToken | `$[0][frame][7]` | turnToken |

Part 文本带 `part[12]=1` 时属于 reasoning summary，普通文本属于可见正文；带 `part[12]=1` 的内联图片是图片模型思考过程中的草图，不作为输出媒体返回，最终图片以普通 Part 另行返回；`part[14]` 是 thought signature。签名可以附在文本、函数调用或独立空 Part 上，下一轮必须原样回传：

| 公开协议 | 签名输入 | 签名输出 |
| --- | --- | --- |
| OpenAI Chat | assistant tool call 的 `extra_content.google.thought_signature` | tool call 的同名扩展字段 |
| OpenAI Responses | `reasoning.encrypted_content` 紧邻后续 `function_call` | `include` 含 `reasoning.encrypted_content` 时为 reasoning item 的 `encrypted_content` |
| Anthropic | `thinking` block 的 `signature` 或 `redacted_thinking` block 的 `data` | thinking block 的 `signature` |
| Gemini | 数据 Part 或独立 Part 的 `thoughtSignature` | Part 的 `thoughtSignature` |

OpenAI Chat 的 assistant tool call 未带 `extra_content` 时，服务按调用 ID、函数名和参数补回本进程最近签发的签名；查不到时写入 `skip_thought_signature_validator`。

Playground 通道的历史模型轮与官网同形：服务在进程内按 API key 与对话摘要保存最近 1000 次生成的模型轮，内容为上游按帧给出的思考 Part、正文 Part、函数调用与只带签名的空文本 Part（`[null,"",…,<signature>]`），以及最后一帧的 turnToken。

客户端回传的模型轮与保存的回复在正文（忽略空白）、函数调用名称与参数上相同、且之前的对话相同时，发往上游前换成保存的 Part，函数调用沿用客户端的 ID，历史中最后一个模型轮的 turnToken 写入根消息 field 12。带内联媒体的回复与以模型轮结尾的请求不保存；`STRIP_THOUGHT_SIGNATURES` 打开时不补回。

模型轮的图片签名：图片模型给输出图片附约 1 MB 的思考签名，GenerateContent 按目标模型处理历史中的图片：

| 目标模型 | 图片带签名 | 图片没有签名 | 发送内容 |
| --- | --- | --- | --- |
| 不输出图片 | 多数返回 400 `Request contains an invalid argument` | 接受 | 图片留在原轮，去掉签名 |
| 输出图片 | 接受 | 返回 400 `Image part is missing a thought_signature` | 带签名的原样保留，没有签名的移到下一个用户轮开头 |

- 正文与函数调用的签名换模型后仍被接受，原样发送
- 图片的签名换成 `skip_thought_signature_validator` 或正文的签名时请求成功，但图片模型看不到这张图
- OpenAI Chat 与 Anthropic 的回传内容不含图片签名，按没有签名处理；CountTokens 不校验图片签名

Anthropic redacted thinking block 以 `data` 承载同一份不透明状态；适配器在输入与输出两侧保留该值。流式响应不输出文本之后到达的签名。

reasoning summary 是服务端返回的摘要文本。thought signature 作为下一轮请求的协议状态字段原样回传。

协议核心按网络顺序输出 `text`、`reasoning`、`tool_call`、`executable_code`、`code_execution_result`、`grounding`、`citation`、`media`、`thought_signature`、`usage`、`finish` 和 `error`。

### Grounding 与引用

grounding metadata 字段：

| JSON 索引 | 内容 |
| ---: | --- |
| 0 | search entry point `[renderedContent?, sdkBlob?]` |
| 1 | grounding chunks |
| 2 | grounding supports |
| 3 | retrieval metadata，动态分数位于子索引 1 |
| 4 | web search queries |
| 5 | 第二个 repeated web search query 槽 |
| 6 | Maps widget context token |

索引 `4`、`5` 按槽位与元素顺序合并并去重。

`oneof` 表示同组字段中最多选择一种值。

- grounding chunk 的 oneof 索引 `0/1/2` 分别为 web、retrieved context、maps，内部字段依次为 URI、title、text、place ID
- support 为 `[segment, chunkIndices, confidenceScores]`，segment 为 `[partIndex,startIndex,endIndex,text]`：起止为片段在所属文字 Part 中的 UTF-8 字节位置，partIndex 由上游省略
- Gemini 协议原样输出；其他协议的引用按片段文字找到所属 Part，位置换算到全部正文
- candidate citations 的 entries 位于 metadata 索引 0，每项 URL 在索引 2、title 在索引 3

包含 web chunk、maps chunk、正文 support、检索分数和查询词的 raw metadata：

```json
[
  ["<div>Search results</div>", "SDK_BLOB"],
  [
    [["https://example.com/gemini", "Gemini Guide", "Protocol overview"]],
    [null, null, ["https://maps.google.com/?cid=1", "Google Taipei", "", "ChIJ_demo"]]
  ],
  [
    [[0, 0, 12, "Gemini Guide"], [0], [0.98]]
  ],
  [null, 0.91],
  ["Gemini AI Studio protocol"],
  null,
  "MAPS_WIDGET_CONTEXT_TOKEN"
]
```

Code Execution 的 language code 为 `0=LANGUAGE_UNSPECIFIED`、`1=PYTHON`。执行结果 outcome code 为 `0=OUTCOME_UNSPECIFIED`、`1=OUTCOME_OK`、`2=OUTCOME_FAILED`、`3=OUTCOME_DEADLINE_EXCEEDED`。

### Usage

完成帧 usage：

| 数组索引 | 语义 | 规范字段 |
| ---: | --- | --- |
| 0 | input tokens | `input_tokens` |
| 1 | visible output tokens | `output_tokens` |
| 2 | total tokens | `total_tokens` |
| 3 | 输入中命中上游隐式缓存的 tokens | `cached_tokens` |
| 7 | tool tokens | `tool_tokens` |
| 9 | thought tokens | `reasoning_tokens` |

完整 usage 按上游原值返回；请求带系统指令时，上游把系统指令 user 角色的 1 个 token 计入 input、total 与 TEXT 输入模态，Gemini API 不计，服务从这三处减去。上游每帧都带累计 usage，服务把它写入该帧的事件。完成帧省略 visible output tokens 时，服务按上游 total 与其余分类字段恢复该值。完整 usage 缺失时，内置 Gemini SentencePiece tokenizer 在本地统计可观测输入、工具声明、reasoning summary 和实际输出。

各公开协议的用量字段：

| 统计 | OpenAI Chat | OpenAI Responses | Anthropic |
| --- | --- | --- | --- |
| 输入 | input + tool | input + tool | input + tool |
| 输出 | visible output + reasoning | visible output + reasoning | visible output + reasoning |
| 缓存命中 | `prompt_tokens_details.cached_tokens` | `input_tokens_details.cached_tokens` | `cache_read_input_tokens` |
| 思考 | `completion_tokens_details.reasoning_tokens` | `output_tokens_details.reasoning_tokens` | `output_tokens_details.thinking_tokens` |

- Chat 与 Responses 的缓存命中数包含在输入统计内
- Anthropic 的 `input_tokens` 为输入统计减去缓存命中数，`cache_creation_input_tokens` 为 0
- Chat 的 `prompt_tokens_details` 与 `completion_tokens_details` 另含 `audio_tokens`（上游音频模态细分之和）与值为 0 的 `accepted_prediction_tokens`、`rejected_prediction_tokens`
- Gemini 分别投影 `promptTokenCount`、`candidatesTokenCount`、`thoughtsTokenCount` 与 `totalTokenCount`，在命中缓存时输出 `cachedContentTokenCount`；`usageMetadata` 省略值为 0 的计数
- Build 通道的缓存命中数来自 `usageMetadata.cachedContentTokenCount`；上游给出 `billedToolCalls`、`toolCallStats`、`modelInvocationTokenCounts`、`rawPromptTokenCount` 与 `nonGroundingModelInvocationTokenCounts` 时原样输出，这些字段只出现在 Build 通道
- 隐藏思考用量来自上游 usage field 9；本地 fallback 统计服务端返回的 reasoning summary

Anthropic 流式 `message_start` 在首个上游帧带输入用量时写入该用量，否则写入本地输入估算：收到请求时取下文本与工具 JSON，在后台用内嵌 Gemma 3 分词模型计数，与等待上游首个事件同时进行，1 KB 以上文本的计数按内容缓存；最终 `message_delta` 使用完成 usage 覆盖为权威输入与输出统计。

携带 stop sequence 的 GenerateContent 与 CreateInteractionStream 请求并行执行同账户 `CountTokens`。正文匹配实际序列时，协议核心关闭生成流，使用 `CountTokens` 的输入总数以及已输出的正文、reasoning 和工具统计构造最终 usage；计数失败时仍返回 `stop_sequence` 终态并省略 usage。

### 自动续写

ListModels 能力码 91（目录能力 `output_continuation`）的模型分轮生成超过单轮上限的输出，输出长度上限为该模型的 `inputTokenLimit`。官网页面的单轮上限对全部这类模型都是 32768（`gemini-4-neon`、`gemini-4-hydrogen`、`gemini-4-carbon` 的首轮请求现场相同）。服务的单轮上限由 `OUTPUT_CONTINUATION_STEP` 决定，取 1 到 1048576 的整数，默认 32768，请求与官网相同；设置值照原样发送，不按目录截短，上游拒绝时返回上游的原因：

1. 请求的 generation config field 46 为 `1`，根 field 11 省略（无后续字段时根数组省略末尾空项，最短 5 项至 field 5 proof）；max output 大于单轮上限时首轮发送单轮上限
2. 候选 field 9（JSON 索引 8）给出续写 token。完成帧以 `max_tokens` 结束且同一帧带 token、本轮上限小于请求的输出总量，或以终止原因 22 结束时，本轮不形成终态
3. 下一轮复制原请求，沿用首轮写入的 field 5 proof，根消息 field 17 写入最近的 token，max output 为 `min(输出总量, (轮次 + 1) × 单轮上限)`，轮次从 0 计
4. 终止原因 22 而响应没有 token 时请求失败

- 各轮正文、思考与工具事件按顺序输出为一个响应，终态取最后一轮
- usage 以最后一轮为基础，visible output、thought 与 tool tokens 逐轮累加，total 为最后一轮 total 加之前各轮的这三项
- 未指定输出上限时，输出总量为模型的 `inputTokenLimit`；官网页面的默认值为模型的 `outputTokenLimit`
- 输出总量超过单轮上限的自动续写请求只经 Playground 调度；未指定输出上限且含 File Search、`serviceTier`、`store:false` 等经 Build 通道发送的设置时仍可经 Build，按 Build 的单轮上限发送
- 上游连续 `REQUEST_TIMEOUT` 没有数据时请求以超时结束，续写轮之间等待响应的时间同样计入
- 每个续写轮在日志中记一条“上游调用”，模式后附 `续写=<轮次>`
- 请求经两轮以上仍以 `max_tokens` 结束时，日志记一条提示，说明可在设置中调大长输出每轮上限

续写 token 可由其他账户接续：续写轮以 401、403、429 或 5xx 失败、账户在发送前进入冷却或连接断开时，未指定账户、不含文件与内联媒体的请求换到本请求尚未用过的其他账户（连接断开或返回 404、协议错误码 5 时只换到空闲账户，没有时在原账户重发一次），以该账户的新 proof 重发同一续写轮，之后各轮沿用这个 proof。额度失败的账户按额度冷却规则冷却，用量明细记为最后生成的账户。

### Finish 与错误

| code | reason | code | reason |
| ---: | --- | ---: | --- |
| 0 | unspecified | 1 | stop |
| 2 | max_tokens | 3 | safety |
| 4 | recitation | 5 | other |
| 6 | language | 7 | blocklist |
| 8 | prohibited_content | 9 | spii |
| 10 | malformed_function_call | 11 | image_safety |
| 12 | unexpected_tool_call | 13 | too_many_tool_calls |
| 14 | image_prohibited_content | 15 | image_other |
| 16 | no_image | 17 | image_recitation |
| 18 | missing_thought_signature | 19 | malformed_response |
| 22 | continuation | 其他整数 | `provider_<code>` |

Build 通道的 Gemini API 终止原因去掉 `FINISH_REASON_` 前缀后转为上表的同名小写原因，上表没有的名称为 `provider_<小写名称>`。

以下两项同时成立时，服务以同一请求重新生成。一个请求合计最多再生成 3 次，换到其他账户重新生成的也计入，之后按最后一次的终止原因或中断错误结束：

- 上游以 `malformed_function_call`、`unexpected_tool_call` 或 `malformed_response` 结束，或流在完成帧之前中断、以 5xx 流尾状态结束
- 这次生成没有输出正文、函数调用与媒体；不输出给客户端的搜索、网址上下文、地图与文件检索步骤不计入，MCP 调用计入

重新生成所用的账户：

- 以上述终止原因结束，或流正常关闭而没有完成帧时，留在原账户
- 连接断开、以 5xx 流尾状态结束，或重新生成的请求返回 404、协议错误码 5 时，换到能立即使用的其他账户，原账户不冷却；没有空闲账户（含换号间隔内被其他请求占用），或换号次数已达 `MAX_ACCOUNT_SWITCHES` 时留在原账户，不排队
- 重新生成的请求以 401、403、429 被拒或账户在发送前进入冷却时，按额度与账户规则冷却原账户（401 确认登录失效后停用）后换号，其他账户都忙时排队等待；其他账户都接不了时回到本次请求中只断开过连接的账户，仍没有时以该错误结束
- 指定账户、引用上传文件或带内联媒体的流式请求，以及 Build 通道的请求，重新生成时留在原账户
- 还没有内容输出给客户端时（非流式请求，或没有要求输出思考），换号后由新账户从头执行请求，其他账户都失败时在原账户再试一次；带内联媒体的请求同样换号，媒体在新账户重新上传。3 次用完后不再回到原账户，还有没用过的账户时按首个事件之前的规则换号
- 上游已调用 MCP 工具，或 agent 后台任务已开始输出时，请求不再发往任何账户，非流式请求同样以该错误结束，已执行的操作不会重复
- 换号与首个事件之前的换号按同样的规则计入 `MAX_ACCOUNT_SWITCHES` 与 `MAX_QUOTA_SWITCHES`，次数共用；请求记录与用量归最后生成的账户，之前的账户记入各次尝试
- 客户端取消后不重新生成，也不换号

MCP 请求的重发：MCP 工具由上游执行，请求发往上游两次，工具可能执行两次。声明 MCP 服务器的请求在收到工具步骤之前失败时，重新生成、换号与恢复后的重放都按以下规则判断：

- 上游已有回应（5xx 状态，或 200 响应头之后的断开、流尾错误与缺少完成帧），或请求已发出而首个事件超时时，不再发送，以原错误结束，并写明 MCP 工具可能已经执行、没有自动重试
- 请求没有发出、上游以 4xx 拒绝，或发出后没有任何回应就断开连接时，照常重发
- 上游正常结束、只是结束原因可以重新生成时，没有工具步骤表示工具没有执行，照常重新生成

经 `CreateInteractionStream` 生成的模型按同样的规则重新生成；Deep Research 与 `background` 任务的流中断时重新连接原任务，不重新生成。

重新生成时的输出规则：

- 被重新生成取代的那一次的网页来源、引用与思考签名丢弃
- 非流式请求丢弃被取代那一次的思考；流式请求已输出的思考保留，之后接着输出重新生成那一次的思考
- 每次重新生成从头匹配停止序列，上一次暂存的停止序列前缀丢弃
- 每次重新生成在请求日志中记一条“重新生成”，写明第几次与原因（中断错误或结束原因）；换号时记一条“账号切换”，因账户被拒而换号的只记这一条

两个通道第一次带终止原因的帧中的内容事件标记为结束帧，自动续写中转入下一轮的帧不标记；Gemini 流式输出把结束帧的内容放进最后一块。

候选 field 5（`$[0][frame][0][0][4]`）为安全评级 `[[null, null, 类别, 概率, blocked?], ...]`，类别编号与安全设置相同，概率 `NEGLIGIBLE`=1、`LOW`=2、`MEDIUM`=3、`HIGH`=4；输入拒绝帧 `[null,[block_reason,ratings?,message]]` 的 ratings 为同形数组。Build 通道读取候选与 `promptFeedback` 的 `safetyRatings`。

generation config、安全设置、工具与转写配置在选择账户前按各账户已载入的模型目录校验，任一账户的条目接受即通过。

- 流式请求在写出响应头前等待首个事件：参数错误与首个事件之前的上游错误按非流式返回 HTTP 状态与错误对象；10 秒内没有事件时先写出响应头，此后的错误以各协议的流内错误事件返回；流内错误与响应头之前的错误给出同一重试时间：Gemini 错误对象的 details 带 RetryInfo，OpenAI 与 Anthropic 的错误消息末尾写 Please try again in <秒数>s.
- 非流式请求收齐上游事件后再输出，上游流中途中断或在完成帧之前结束时换号重发
- `NONSTREAM_KEEPALIVE=true` 时，Chat Completions、Responses、Messages、Gemini `generateContent`、Interactions 与图片生成的非流式请求在 10 秒内没有结果时先写出 `200`、`Content-Type: application/json` 与 `X-Accel-Buffering: no`，之后每 10 秒写出一个换行，结果就绪后写出 JSON 正文；此后的错误以各协议的错误对象作为正文，访问日志与请求账本记录错误的 HTTP 状态
- `FAKE_STREAM=true` 时，上述协议的流式请求按非流式方式生成：收齐上游事件、中途中断时换号重发，再以各协议的流式事件输出；等待期间按下文的流式心跳保持连接

错误响应根形状为 `[null,[code,message,...]]`。

上游拦截请求时帧为 `[null,[block_reason,null,message],usage]`，可以是首帧，也可以在正文、思考或函数调用之后到达，原因为 block_reason 的小写名（`safety`=1、`other`=2、`blocklist`=3、`prohibited_content`=4、`image_safety`=5），usage 为上游计入的输入用量。

`safety`、`blocklist` 与 `prohibited_content` 是上游按输入本身拦截（如 `The prompt could not be submitted`），同一输入重发仍被拦截，按输入拒绝处理；`other` 等其余原因按内容策略类原因结束处理。

协议核心保留 HTTP 状态、协议 code 与 message；公开适配器映射为 OpenAI、Anthropic 或 Gemini 错误对象。Chat、Responses、Anthropic Messages 与 Gemini GenerateContent 将媒体模型的普通文本作为文本结果输出；专用图片端点要求图片结果。终态如下：

- HTTP/协议错误形成失败
- 读取上游响应时连接中断或上游流在完成帧之前结束，报告为上游流中断，管理端请求记录写明已接收帧数
- 上游以内容策略类原因（safety、recitation、blocklist、prohibited_content、spii 与对应的图片原因）结束或以 `other`、`image_safety` 拦截请求时形成失败：还没有输出时返回 HTTP 502 与各协议的错误对象，已开始流式输出时以流内错误结束，错误消息写明结束原因与上游说明
- 上游按输入本身拦截请求时形成输入拒绝：
  - 还没有输出时 Gemini 按官方 API 返回 200、不含候选的 `promptFeedback`（`blockReason`、`blockReasonMessage`、`safetyRatings`）、`usageMetadata` 的输入用量、`modelVersion` 与 `responseId`，流式请求为同一内容的一块
  - Chat 与 Responses 返回 400 `invalid_prompt`，Anthropic 返回 400 `invalid_request_error`
  - 已开始流式输出时 Gemini 以同一 `promptFeedback` 块结束，其余协议以流内错误结束
- 上游以 `malformed_function_call`、`unexpected_tool_call` 或 `malformed_response` 结束、重新生成后仍如此且这次生成没有正文、思考与函数调用时，Chat、Responses 与 Anthropic Messages 形成失败：还没有输出时返回 HTTP 502 与各协议的错误对象，已开始流式输出时以流内错误结束，错误消息写明结束原因；Gemini 按官方 API 以该 `finishReason` 正常结束；有输出时按下文的终态转换结束
- 已输出函数调用之后，上游以内容策略类原因结束、拦截请求、以流尾错误结束或在完成帧之前中断时，这一轮按 `stop` 正常结束，客户端收到完整的函数调用；上游错误写入服务日志警告，内容策略类原因同时作为请求记录的终止原因
- 其余上游 finish reason 作为正常终态保留并映射到各公开协议

各协议的具体终态转换如下：

| 上游终态 | OpenAI Chat | OpenAI Responses | Anthropic Messages | Gemini GenerateContent |
| --- | --- | --- | --- | --- |
| `stop` 且包含函数调用 | `tool_calls`，旧式 `functions` 请求为 `function_call` | `completed`，保留 function call item | `tool_use` | `STOP`，保留 functionCall Part |
| `stop_sequence` | `stop` | `completed` | `stop_sequence` 与实际序列 | `STOP` |
| `max_tokens` | `length` | `incomplete/max_output_tokens` | `max_tokens` | `MAX_TOKENS` |
| `continuation` | `length` | `incomplete/max_output_tokens` | `max_tokens` | `CONTINUATION` |
| `provider_*` | `content_filter` | `incomplete/content_filter` | `refusal` | 对应 Gemini 枚举或 `OTHER` |
| other、language、malformed_function_call、malformed_response、签名缺失等其他终态 | `stop`，含函数调用时 `tool_calls` | `completed` | `end_turn`，含函数调用时 `tool_use` | 对应 Gemini 枚举 |

`provider_*` 终态优先于同一结果中的工具调用终态，已产生的正文、reasoning、工具事件和 usage 保持在响应中。

`provider_*` 在 Chat choice、Responses response、Anthropic message 或 `message_delta` 的 `provider_finish_reason` 中保留原值；Gemini 对 Build 通道的 `provider_<名称>` 输出大写的原枚举名，对 Playground 的 `provider_<编号>` 输出 `OTHER` 并用 `finishMessage` 保留编号。

`malformed_response`（Playground 编号 19）在 AI Studio 页面显示为 `Content blocked`。

## 6. 函数、Google 工具、Drive 与媒体

### 函数与 Google 工具

根 field 7 是 repeated Tool：

| 工具 | Tool 数组形状 |
| --- | --- |
| Function declarations | `[null, [[name, description?, schema?, null, behavior?], ...]]` |
| Code Execution | `[[]]` |
| Google Search | `[null,null,null,[null,[searchTypes]]]`，searchTypes 索引 0 为 `[]` |
| Image Search | 同一 Search tool，searchTypes 索引 1 为 `[]` |
| URL Context | 8 槽数组，索引 7 为 `[]` |
| Google Maps | 11 槽数组，索引 10 为 `[]`，`enableWidget` 时为 `[true]` |
| Computer Use | 6 槽数组，索引 5 为 `[null, null, environment, null, excludedPredefinedFunctions?]`，environment 浏览器为 `1` |
| MCP | 9 槽数组，索引 8 为 `[[name, [url, headers?, timeout?, sseReadTimeout?, terminateOnClose?], allowedTools?], ...]`；headers 为按键排序的 `[[key, value], ...]`，Duration 为 `[seconds, nanos]`，allowedTools 为 `[[toolName, ...]]` |

FunctionDeclaration field 5 为 `behavior`，只在 Live 会话的函数声明中发送：`BLOCKING` 编码为 `1`，`NON_BLOCKING` 编码为 `2`；`UNSPECIFIED` 与省略相同，不写该字段，其他取值在建立会话前返回 `invalid_request` 错误帧。Build 通道写入 Gemini API 字段 `behavior`。generateContent 与 Gemini API 一样不使用 `behavior`。发往 Playground 与 Live 通道的函数名须满足首字符 `[a-zA-Z_]`、其余 `[a-zA-Z0-9_.-]` 且长度不超过 63；仅首字符不合法且补前缀后不超长时补 `f_`，含非法字符或超长时规范化并附原名哈希；同请求内改写冲突时再附带序号哈希确保唯一，声明、历史、工具提示词与工具结果统一改写，返回时还原为原名。

Search tool 的 index `3` 是 `[timeRange?,searchTypes]`。timeRange 为 `[start?,end?]`，每个时间值编码为 `["<UNIX_SECONDS>"]`；searchTypes 的索引 `0/1` 分别启用 web 与 image search。

公开工具名称归一化后再生成上述 Tool 数组：

| AI Studio 工具 | OpenAI Chat / Responses | Anthropic | Gemini |
| --- | --- | --- | --- |
| function declarations | `function` | 空 type 或 `custom` | `functionDeclarations` |
| Google Search | `web_search`、`web_search_preview` | `web_search_*` | `googleSearch`、`googleSearchRetrieval` |
| Image Search | `image_search` | `image_search` | `imageSearch` |
| URL Context | `url_context` | `web_fetch_*`、`url_context` | `urlContext` |
| Code Execution | `code_interpreter` | `code_execution_*` | `codeExecution` |
| Google Maps | `google_maps` | `google_maps` | `googleMaps` |
| Computer Use | — | — | `computerUse` |
| MCP | — | — | `mcpServers` |

Interactions 的 `google_search`、`google_maps`、`computer_use`、`mcp_server` 与 `file_search` 工具分别对应上表的 Google Search 或 Image Search、Google Maps、Computer Use、MCP 与 Gemini `fileSearch`。File Search 只经 Build 通道发送。

根 field 7 按请求声明逐项编码，函数声明和各类 Google 工具按上表对应的 Tool entry 编码。模型的工具范围取自实时能力码：

- 模型不支持的函数声明与 Google 工具在发送前丢弃；声明的工具全部丢弃时工具选择按 `auto` 处理
- 模型没有 function declarations 能力时，历史函数调用与结果改写为 `{"functionCall":{"args":…,"name":…}}`、`{"functionResponse":{"name":…,"response":…}}` 文本

根 field 14 为 ToolConfig；field 1 retrieval config 为 `[[latitude, longitude]?, languageCode?, timezone]`。field 3 `include_server_side_tool_invocations` 在以下情况为 `true`，由上游在同一轮内执行服务端工具并返回函数调用：

- 客户端设置 `includeServerSideToolInvocations`
- 请求同时携带函数声明与 Google 工具、MCP
- 请求声明 URL context 或 MCP 服务器

声明 URL context 时：

- Playground 只在 `URL_CONTEXT` 工具结果的 `url_metadata` 中给出各网址的读取状态，响应末帧的 grounding 只有读取成功的来源链接
- 服务只在客户端要求工具步骤或有函数调用时输出这些步骤与签名；回传工具步骤的签名时上游返回 400 `Invalid thought signature`

只声明 MCP 服务器时同样不输出这些步骤与签名，服务据此得知工具已经执行，不再重新发送请求。

编码器将全部函数声明合并为一个 Tool entry；Google Search 与 Image Search 合并为一个 search entry 并分别占用 `searchTypes` 索引 `0/1`；Code Execution、URL Context 与 Maps 各占一个 entry。Google Maps 与 Code Execution/URL Context 构成互斥工具组，每个请求选择其中一组。Anthropic server tool 的定义规则见“Anthropic Messages”节。

Playground 的 `GenerateContent` 与 `CountTokens` 接受最长 63 字符的函数名。更长的名称在函数声明、历史函数调用与函数结果中统一编码为原名的前 50 个字符、`_` 与原名 SHA-256 前 6 字节的十六进制，共 63 字符；上游返回的函数调用在交给公开协议前换回声明的原名。写代码助手与 Live 会话按原名发送。

函数 JSON Struct 使用 protobuf `Struct/Value` 数组：map 为 `[[[key,value],...]]`；Value oneof 索引 `0..5` 分别表示 null、number、string、bool、Struct、ListValue。对象键排序后编码。

例如以下函数参数：

```json
{
  "city": "Taipei",
  "days": 2,
  "metric": true,
  "note": null,
  "units": ["C", "F"]
}
```

编码后的 Struct 为：

```json
[
  [
    ["city", [null, null, "Taipei"]],
    ["days", [null, 2]],
    ["metric", [null, null, null, true]],
    ["note", [0]],
    [
      "units",
      [
        null,
        null,
        null,
        null,
        null,
        [[[null, null, "C"], [null, null, "F"]]]
      ]
    ]
  ]
]
```

完整 function call Part 的关键槽位为：

```json
[
  null,
  null,
  null,
  null,
  null,
  null,
  null,
  null,
  null,
  null,
  ["multiply", [[["a", [null, 21]], ["b", [null, 2]]]], "call_01"],
  null,
  null,
  null,
  "!THOUGHT_SIGNATURE"
]
```

其中 Part 索引 `10` 保存 function call，索引 `14` 保存 thought signature。

Playground 的函数参数载体和结构化输出 Schema 使用以下 protobuf fields：

| JSON Schema | Field | JSON Schema | Field |
| --- | ---: | --- | ---: |
| `type` | 1 | `format` | 2 |
| `description` | 3 | `nullable` | 4 |
| `enum` | 5 | `items` | 6 |
| `properties` | 7 | `required` | 8 |
| `minProperties` | 9 | `maxProperties` | 10 |
| `minimum` | 11 | `maximum` | 12 |
| `minLength` | 13 | `maxLength` | 14 |
| `pattern` | 15 | `example` | 16 |
| `oneOf` | 17 | `anyOf` | 18 |
| `allOf` | 19 | `not` | 20 |
| `maxItems` | 21 | `minItems` | 22 |
| `propertyOrdering` | 23 | | |

结构化输出 Schema 归一化规则：

| 输入结构 | 编码结果 |
| --- | --- |
| 可选字段显式 `null` | 移除未设置字段；`example:null` 保留为数据值，`const` 按常量规则校验，属性名称保留 |
| 零参数函数的空定义、`null`、`{}` 或 `true` | object 参数结构 |
| 开放的 `{}`、`true` 与缺少元素定义的 array | 开放节点：可空的 `anyOf`，分支为 string、number、boolean 与元素为这三种的 array |
| Gemini `type:"TYPE_UNSPECIFIED"` | 按无类型节点处理 |
| 非负整数约束写成字符串 int64 或 `1.0` | 按整数编码 |
| `items:false` | 空数组约束 `maxItems=0`；与正数 `minItems` 同时设置时返回参数错误 |
| `not:false` | 移除空否定约束 |
| `not:true`、`not:{}`、根 `false`、必填属性的 `false` | 返回禁止所有值的参数错误 |
| 可选属性的 `false` | 移除该属性 |
| `not:{type:"null"}` | 设置 `nullable=false` |
| 字符串或字符串数组形式的 `not` | 字符串枚举排除约束 |
| `$schema`、`default`、`additionalProperties`、`exclusiveMinimum`、`exclusiveMaximum`、`uniqueItems`、`multipleOf`、`examples`、`deprecated`、`readOnly`、`writeOnly`、`propertyNames`、`prefixItems` | 从 wire schema 中省略 |
| `required` 中未在 `properties` 定义的属性 | 补充不限类型的属性定义 |
| 指向根 `$defs` 或 `definitions` 的本地 `$ref` | Playground 工具声明与结构化输出均展开为被引用的定义，完整 Schema 写入说明；循环引用保留开放节点 |
| `type: [T, "null"]` | 根类型 `T` 与 `nullable=true` |
| `anyOf` / `oneOf` 的 null 分支 | 移除 null 分支并设置 `nullable=true` |
| 多个非 null `type` | 开放根节点与完整类型集合的 `anyOf` |
| 组合 Schema 缺少根 `type` | 相同类型的分支推导根类型；混合类型保留开放根节点，相同 `items` 可写入根节点 |
| 其他节点缺少 `type` | 含 `properties` 为 object，含 `items` 或 `prefixItems` 为 array；字符串约束推导 string，其余为开放节点 |
| array 缺少 `items` | `prefixItems` 中带类型的项组成 `anyOf`；其余使用开放元素节点 |
| 其他 Schema 字段 | 按层级与类型编码，完整 Schema 写入说明 |

结构化输出以客户端的 JSON Schema 为输出契约：

- 无法直接编码的 Schema（如数值 `const`、单独的 `null` 类型）按层级与类型编码，根说明附完整 Schema，两个通道使用同一结果
- 含开放节点，或 JSON Schema 含 `additionalProperties`（非 `false`）、`prefixItems`、`propertyNames`、`exclusiveMinimum`、`exclusiveMaximum`、`uniqueItems`、`multipleOf` 的结构化输出，在启用 Build 时使用 Build 通道并原样发送
- 没有账户能经 Build 服务时，这类请求使用 Playground。Playground 的 Schema 没有任意类型与 `additionalProperties` 字段，请求以 JSON 模式发送（`response_mime_type` 为 `application/json`，不带 `response_schema`），完整 JSON Schema 作为最后一段系统指令
- 非对象 Schema 返回参数错误

函数声明以客户端的 JSON Schema 为参数契约：

- Playground 对开放节点、混合联合、引用、数值枚举与常量生成可发送的参数载体，将完整 Schema 放入工具说明；普通可表达声明保持原编码，历史调用与工具结果保持原值
- Playground 参数中带 `properties` 的对象按客户端 JSON 的属性顺序排列，没有 `propertyOrdering` 时以该顺序写入 field 23；`anyOf`、`oneOf` 与 `allOf` 分支内的对象同样按顺序排列属性，与官网一致，这些分支不写 field 23
- Build 使用 `parametersJsonSchema`，保留组合分支与约束
- `strict:true` 和 Gemini `VALIDATED` 在完整工具事件返回前校验原始参数契约；不符合契约的上游调用返回协议错误
- 本地无法编译的 Schema（如外部 URL 引用）只随声明发送，跳过本地校验

`auto` 由模型决定调用，`none` 省略 tools。指定函数使用声明子集；Playground 将调用要求写入生成指令并核对实际返回，Build 使用原生 `functionCallingConfig`。客户端工具选择映射如下：

| 公开协议 | 自动与关闭 | 要求调用 |
| --- | --- | --- |
| OpenAI Chat / Responses | 默认、`auto`、`none` | `required`、named function |
| Anthropic | 默认、`auto`、`none` | `any`、named `tool` |
| Gemini | 默认、`AUTO`、`NONE`、`VALIDATED` | `ANY` 与 `allowedFunctionNames` |

- 要求调用而请求没有任何工具时按 `auto` 生成；允许的函数中没有声明的忽略，全部没有声明时返回 400
- 内容相同的重复函数声明只发送一次，同名而内容不同时返回 400

函数调用响应 Part 为 `[name, Struct, callId?]`；下一轮 function result 使用同一形状并原样带回 thought signature。tool result 按以下顺序关联调用：

1. 按 call ID 关联当前轮尚未返回结果的调用
2. 未匹配且仅剩一个调用时关联该调用
3. 按函数名关联同名调用

- 显式提供的函数名保留，缺少名称时使用所关联调用的名称
- 每个结果对应一个调用；调用与结果之间的助手文本不影响关联，新一轮普通对话开始后重新建立关联
- 关联不到调用的结果（存在歧义或缺少调用记录）以 `{"functionResponse":{"name":...,"response":...}}` 文本作为普通文本 Part 发送，四个协议与 Build 通道相同
- 函数参数和结果使用 JSON object，非对象的参数与结果封装为 `{"result":<VALUE>}`，与 Build 的 Gemini API 编码相同

四个协议的工具结果为内容块数组（每个元素带 `type`）时，文本块以换行相连写成 `{"result":"<文本>"}`，错误结果写成 `{"error":"<文本>"}`；图片、文档、音频与视频块按所属协议的媒体规则转换，作为紧随该函数结果的 Part 发送；其他块以 JSON 文本并入结果文本。Gemini `functionResponse.parts` 中的 `inlineData` 与 `fileData` 同样作为紧随该函数结果的 Part 发送。

### Drive 上传与文件 Part

```text
GenerateAccessToken ["users/me"]
  -> response ["<BEARER_TOKEN>"]
GetAppFolder []
  -> response ["<FOLDER_ID>"]
GET clients6.google.com Drive v3 discovery（每个账户第一次上传前一次）
  -> POST content.googleapis.com Drive multipart/related
       part 1: {"name":"<NAME>","parents":["<FOLDER_ID>"]}
       part 2: Content-Transfer-Encoding: base64
  -> {"kind":"drive#file","id":"<FILE_ID>","name":"<NAME>","mimeType":"<MIME>"}
  -> GenerateContent Part field 6 ["<FILE_ID>"]
```

已知长度的上传与官网对话面板的 gapi 上传相同。URL 的 `key` 为页面的 `x-goog-api-key`，`Content-Type` 为 `multipart/related; boundary="<分隔串>"`，分隔串固定为 `uhgzr7onafciig6fij3kisl4q`。正文按以下顺序拼接（`\r\n` 为 CRLF）：

```text
"\r\n\r\n--<分隔串>\r\nContent-Type: application/json; charset=UTF-8\r\n\r\n\r\n"
<元数据 JSON>
"\r\n\r\n\r\n--<分隔串>\r\nContent-Type: <MIME>\r\nContent-Transfer-Encoding: base64\r\n\r\n\r\n"
<文件的 base64>
"\r\n--<分隔串>--"
```

上传与 discovery 都带 `X-JavaScript-User-Agent: google-api-javascript-client/1.1.0`、`X-Requested-With: XMLHttpRequest`、`X-Goog-Encode-Response-If-Executable: base64` 与 `X-ClientDetails`（账户指纹的 `appVersion`、`platform` 与 User-Agent 按 encodeURIComponent 编码），经 CORS 预检发送。两者的授权方式不同：

| 请求 | 授权 | `Sec-Fetch-*` |
| --- | --- | --- |
| 上传 | bearer token | `Sec-Fetch-Site: cross-site`、`Sec-Fetch-Storage-Access: none` |
| discovery | Cookie、SAPISID 签名与 `X-Goog-AuthUser` | `Sec-Fetch-Site: same-site` |

Drive token、上传和下载使用文件所属账户的固定出口。文件 ID 与账户绑定写入 `runtime-state.json`；生成请求可以组合不同账户的文件，其他账户的文件会临时复制到本次生成账户，复制只选 Drive 可用的账户；失败尝试的副本随即回收，成功尝试的副本在请求结束后回收。副本的绑定带自复制起 48 小时的 `expires_at`，服务在请求进行中退出时由到期资源回收删除。

生成请求的内联附件按大小决定首轮内联或同步上传到本次生成账户的 Drive（复用已上传的缓存时直接引用 Drive file Part）：

- 未命中已上传缓存，且单张图片 ≤ 6 MiB、其他附件 ≤ 4 MiB、单次请求待传附件总大小 ≤ 6 MiB 时，首轮直接以内联数据发送，并在后台异步上传到该账户的 Drive（超时 2 分钟）供后续同内容请求复用
  - 经 Interaction 接口发送的模型与 agent 的非图片附件除外，见“Omni Interaction”节
  - 超出上述大小时先同步上传到 Drive，正文使用 Drive file Part
- 待传内联附件总大小大于 8 MiB 时，调度优先选择已授权 Drive 的账户；选到缺少 Drive 授权或 Drive 空间已满的账户时，200 MiB 以内的附件在该账户直接内联发送，超过 200 MiB 的附件只调度到 Drive 可用的账户，没有这样的账户时返回需要 Drive 的错误
- 经 Interaction 接口发送时，上游只接受内联图片、音频、视频、PDF、文本与 Office 文档，压缩包等其余类型只调度到 Drive 可用的账户，没有这样的账户时返回写明类型与 Drive 不可用原因的 400
- 上传的文件以请求给出的文件名命名，没有文件名时为 `inline-media-<序号>`，模型以这个名称引用附件
- 上传的文件以 `inline-media` 绑定写入该账户的 `runtime-state.json`，记录 MIME、内容的 SHA-256、请求给出的文件名与最近使用时间；这类文件只供生成请求使用，公开文件接口不列出它们
- 同一账户之后的请求中 MIME、内容与文件名都相同、闲置不到 1 小时的附件直接引用该文件；同一请求中相同的附件只上传一次
- 闲置 1 小时且没有进行中的请求引用的文件，在该账户下一次带内联附件的请求结束时删除；没有后续请求时由到期资源回收删除（见“账户持久状态”节）
- `GenerateContent` 返回 404 且请求引用了已上传的内联附件时，服务以 `GET https://www.googleapis.com/drive/v3/files/<ID>` 查询这些文件，解除已不存在的文件的绑定，在同一账户重新上传后重试一次
- 引用了已上传内联附件的请求没有收到响应头就结束时，下列情况使这些文件的缓存到期，下一次发送相同附件重新上传；其余情况继续复用：
  - 请求超时（`REQUEST_TIMEOUT` 或 `FIRST_EVENT_TIMEOUT`），错误同时说明附件可能没有被上游处理
  - 请求被取消，且引用同一文件的请求在取消前等响应头累计达到该模型与通道近 24 小时首字等待的 p95（不足 20 个样本时取最近 20 个）；p95 不足 20 秒或总共不到 20 个样本时按 20 秒，该文件的请求收到首事件后重新累计
  - 备用请求先返回首事件，且它与原请求在同一账户，或原请求已等满上一条的时长
- 文件接口上传的文件由用户管理，服务不重新上传；引用它们的请求在收到响应头前超时时，错误提示重新上传该文件

上传失败时：

- `GenerateAccessToken` 明确返回 `401`、Code 16 和 `OAuth error: unauthorized_client` 时，正文保留原始 inline data Part，账户继续参与普通生成调度
- Drive 上传返回 403 `storageQuotaExceeded` 时，没有上传成功的附件保留原始 inline data Part，已上传与复用的附件照常引用
- 其他令牌与上传错误保持失败语义

MIME 与内容：

- 上传使用公开适配器输出的 MIME 和字节内容
- 内联附件、Files API 上传与下载的外部媒体的 MIME 缺失、不含子类型或为 `application/octet-stream` 时，按内容与文件名识别
- 内容为文本而 MIME 不是 `text/*`、`application/json` 或 `application/x-ipynb+json` 时，以 `text/plain` 发送
- 图片、音频、视频、PDF 等附件的支持范围由所选模型决定
- 普通文本和 YouTube 外部媒体保持各自的 Part 编码

`POST /v1/files` 的未知长度上传使用 Drive resumable upload 和 8 MiB 分块，`GET /v1/files/{id}` 从资源绑定读取文件名、大小、purpose 与创建时间；客户端取消会终止上传并释放账户租约。公开文件字段见“Files、Transcribe 与媒体”节。

### Gemini Transcribe

`gemini-transcribe-1`、`gemini-3.5-transcribe` 等离线转录模型使用 Drive file Part（账户缺少 Drive 授权或 Drive 空间已满时与内联媒体路径一致：200 MiB 以内直接内联，超过时只调度到 Drive 可用的账户，没有时返回需要 Drive 的错误）与 GenerateContent generation config field 32。转录配置子字段如下：

| protobuf field | 内容 |
| ---: | --- |
| 4 | `sourceText`，SMART 模式下供语音改写或删除的原文 |
| 5 | `wordTimestamp`，启用值为 `1` |
| 6 | `diarization`，启用值为 `1` |
| 7 | `customVocabulary`，repeated string（可与 `wordTimestamp`、`diarization` 同时启用；旧字段 `adaptationPhrases` 合并写入此字段） |
| 8 | `languageCodes`，repeated string（旧字段 `languageHints.languageCodes` 合并写入此字段，`languageAuto` 为默认自动检测不发送） |
| 9 | `mode`，`SMART` 为 `2` |

转录元数据位于响应 Part field 23，子字段 1 为文本、2 为 speaker label、3 为 repeated timestamp span（每个 span 的 field 1 为词文本、field 2 与 field 3 分别为 seconds/nanos 起止时间）。公开转录端点见“Files、Transcribe 与媒体”节。

目录 field 79 类型为 `2` 的转录模型经 CreateInteractionStream 发送，设置写入模型目标生成配置的 field 23：

| protobuf field | 内容 |
| ---: | --- |
| 3 | 语言代码，repeated string |
| 4 | `sourceText`，SMART 模式下供语音改写或删除的原文 |
| 5 | 自定义词汇，repeated string |
| 6 | SMART 模式为 `2` |
| 9 | `[[<词级时间 ["word"]>?,<说话人 "speaker">?]]` |

响应先给出完整正文，再以注解（content delta field 10）的 field 7 给出 WordInfo `[<文字>,[<秒>,<纳秒>],[<秒>,<纳秒>],<说话人>]`：开启词级时间时每个词一项，只开启说话人时每段一项。同一说话人首尾相接的词合为一段，与 GenerateContent 的分段相同；分段在正文与注解到齐后输出。

### Nano、TTS 与 Lyria

三类媒体复用 `GenerateContent`：

| 路由 | generation config | 响应 |
| --- | --- | --- |
| Nano image | modalities `[2]`，image config `[aspectRatio?, imageSize?]` | Part field 3 `[mime, base64]` |
| TTS | modalities `[3]`，speech config | Part field 3 音频 chunk |
| Lyria | modalities `[3]` | Part field 3 音频 chunk |

speech config：

- 单声音为 `[[[voiceName]]]`；VoiceConfig field 5 为 Gemini API 已存声音 `voice_...` 或声音复刻密钥 `voicekey_...`，写法为 `[[null,null,null,null,"voice_..."]]`
- TTS 模型的请求没有设置声音时使用模型目录 field 89 第二项的默认声音，目录未给出时为 `Zephyr`
- 多说话人为 `[null,null,[null,[[speaker,[[voiceName]]],...],mode?]]`，mode `1` 为 `VERBATIM`、`2` 为 `CONVERSATIONAL`

文本 Part field 41 为 SpeechMetadata `[speaker?, style?]`；能力码 85 的 TTS 模型要求多说话人请求的每个文本 Part 带 speaker，且台词不写 `## Transcript:`。其他 TTS 模型的文字合为一个 Part，依次为说明、`## Transcript:\n` 与台词；双人时标题在首句台词之前，已有标题时不再添加；各句的风格与对话中间的说明行写作 `说话人: [风格] 台词`。相邻且 MIME 相同的音频 Part 按到达顺序拼接。图片宽高比、图片分辨率与 TTS voice 必须来自当前模型能力选项。

### Imagen

`GenerateImage` 发给实时目录中带 `predict` 方法的模型，WAA proof 位于 field 3，binding 为提示词：

```json
[
  "models/<MODEL_ID>",
  "<PROMPT>",
  "<WAA_PROOF>",
  [<SAMPLE_COUNT>, "<NEGATIVE_PROMPT>", "<ASPECT_RATIO>", "<IMAGE_SIZE>"]
]
```

配置数组中未设置的项为 null，末尾的 null 省略。响应 field 1 为 repeated 图片：1 base64 数据、2 MIME、3 被安全策略拦下的原因（字符串，非空即拦下）。

### Decision

`CreateDecision` 发给实时目录中带 `createDecision` 方法的模型，请求头带权益档位，WAA proof 位于 field 5，binding 为输入中各文本、Base64 数据或 URI（含 YouTube 链接）以空格连接：

```json
[
  "models/<MODEL_ID>",
  [<INPUT_CONTENT>...],
  [["<QUESTION_KEY>", [[<INSTRUCTION_CONTENT>...], <NOUL>, <CHOICE>, <SCORE>]]...],
  null,
  "<WAA_PROOF>"
]
```

Content 与 Interaction 输入步骤的内容块是同一消息，只写下表中的一项：

| field | 类型 | 写法 |
| ---: | --- | --- |
| 1 | 文本 | `[["<TEXT>"]]` |
| 2 至 5 | 依次为图片、音频、文档与视频 | `[<MIME 枚举>, "<BASE64>", "<URI>", <分辨率>]` |

- MIME 枚举与 Omni Interaction 相同；枚举表没有 `audio/webm`，WebM 音频以 Opus 枚举 `11` 发送，上游按内容识别封装
- URI 为 HTTPS 链接，或视频 field 中的 YouTube 链接（MIME 枚举 `1`）
- Office、OpenDocument 与文本文档没有枚举，另在文档的 field 6 写 MIME，写法与 Omni Interaction 的内联附件相同

问题只写类型对应的一项，末尾的 null 省略：noul 为 `[]` 或 `[["<TRUE_DESCRIPTION>", "<FALSE_DESCRIPTION>"]]`，choice 为 `[[["<OPTION_ID>", "<DESCRIPTION>"]...]]`，score 为 `[["<LEVEL_0>", "<LEVEL_1>"...]]`。

响应 field 1 为 `["<QUESTION_KEY>", <ANSWER>]` 列表。回答字段：

| 回答 field | 内容 |
| ---: | --- |
| 1 | 置信度 |
| 4 | noul，第 2 项为为真的概率 |
| 5 | choice，第 1 项为选中的选项，第 2 项为 `[["<OPTION_ID>", <概率>]...]` |
| 6 | score，第 1 项为期望等级，第 4 项为 `[[<等级>, <概率>]...]`，第 5 项为 `[[<等级>, "<说明>"]...]` |

响应 field 2 为用量：1 输入 token、2 `[[<模态>, <token>]...]`（1 文本、2 图片、3 音频，视频计为图片帧与音轨）、10 总 token。

输入被拦截时响应 field 1 为 null，field 3 为 `[<拦截原因>, "<说明>"]`，原因编号与 GenerateContent 的 prompt 拦截原因相同（1 safety、2 other、3 blocklist、4 prohibited_content、5 image_safety）。

### Omni Interaction

模型目录 field 79 类型为 `2` 且不是后台任务的非语音模型（`gemini-omni-1.1-flash`、`gemini-omni-flash-preview`）不接受 `GenerateContent`，四套公开生成接口对这类模型改用 `CreateInteractionStream`。账户选择、Worker 与 WAA 与 GenerateContent 相同。WAA proof 位于 field 5，binding 为发送的文本与内联附件的 Base64 按内容顺序以空格连接：

```json
[1, 1, null, <INTERACTION>, "<WAA_PROOF>", 1]
```

| interaction 索引 | 内容 |
| ---: | --- |
| 6 | system instruction |
| 17 | `["models/<MODEL_ID>", [null,null,null,null,null,<THINKING_LEVEL>,1,<MAX_OUTPUT_TOKENS>]]`，历史中没有模型输出时配置索引 24 为 `[]`，设置视频任务时为 `[<TASK>]`（`1`–`5` 依次为 text_to_video、image_to_video、reference_to_video、edit、extend） |
| 26 | `[[<STEP>...]]`，用户 step 为 `[[<CONTENT>...]]`，模型 step 为 `[null,[<CONTENT>...]]`；文本 content 为 `[[<TEXT>]]`，内联附件 content 见下文，Drive 附件 content 为 `[null×8,["<DRIVE_FILE_ID>"]]` |
| 53 | 输出格式 `[[[null,null,null,[null,null,null,<ASPECT>,[<SECONDS>],<RESOLUTION>]]]]`：宽高比 `1` 为 16:9、`2` 为 9:16，分辨率 `1`–`4` 为 360p、720p、1080p、4k，省略时取模型 `video_output_resolutions` 的第一项；任务为 `edit` 时 interaction 只到索引 26 |

音乐模型（`lyria-4`）与官网音乐页相同：外层为 `[1, null, null, <INTERACTION>, "<WAA_PROOF>", 1]`，interaction 索引 13 的输出模态始终为 `[3]`，模型轮的音频在签名步骤 `[null,null,["<SIGNATURE>"]]` 之后以内联 content `[null,null,[<MIME 枚举>,"<BASE64>",null,null,null,null,"<MIME>"]]` 回放。

图片模型的配置索引 12 为 `[<ASPECT>,<SIZE>,null,null,<TASK>]`：分辨率省略时取目录 field 91 的默认值，`auto` 时不发，放大任务为 `1`；指定背景时 interaction 索引 54 为 `[null,null,[null,null,null,null,null,<BACKGROUND>]]`（`1` auto、`2` transparent、`3` opaque），同时另有输出格式时并入索引 53 的列表。

thinking level 取值 MINIMAL=1、LOW=2、MEDIUM=3、HIGH=4，由 `reasoning_effort` 或思考预算按模型支持的等级换算，默认使用目录默认等级；目录没有思考档位能力的模型省略该项。

Interaction 请求的内容转换：

- 接受 user、assistant 与 tool 消息，tool 消息按 user 处理，相邻同角色消息合并为一个 step
- 历史函数调用、函数结果与代码执行改写为 Gemini API JSON 文本，assistant 消息中的附件移到下一个 user step
- 内联图片以 Base64 直接发送；其他内联附件先上传到所选账户的 Drive，再以 file ID 引用，文件 ID 不参与 binding；账户没有可用的 Drive 时其他附件同样内联，大小上限与选号见“Drive 上传与文件 Part”节
- 内联附件的 content 按类型写在 field 2 至 5，Base64 参与 binding：

| 类型 | content |
| --- | --- |
| 图片 | `[null,[<MIME 枚举>,"<BASE64>"]]` |
| 音频 | `[null,null,[<MIME 枚举>,"<BASE64>",null,null,null,null,"<MIME>"]]` |
| PDF | `[null,null,null,[1,"<BASE64>"]]` |
| Office 与 OpenDocument | `[null,null,null,[null,"<BASE64>",null,null,null,"<MIME>"]]` |
| 文本、代码、JSON 与 ipynb | `[null,null,null,[null,"<BASE64>",null,null,null,"text/plain"]]` |
| 视频 | `[null,null,null,null,[<MIME 枚举>,"<BASE64>"]]` |

- 模型目录能力码含 `108` 时，图片与视频内容块的 field 4 为输入分辨率，取值与 GenerateContent 相同；请求级分辨率写到没有单独设置的附件上，以 Drive 文件 ID 引用的附件没有这个字段；其他模型不发送分辨率
- 上游按内容识别媒体，枚举缺省时返回 code 3 `Missing/unsupported mime_type`；枚举表没有的图片与视频写该类的缺省枚举（JPEG、MP4），文本的其他子类型上游不接受，都写 `text/plain`
- 音频附件由上游以 code 3 `Audio input modality is not enabled for this model` 拒绝，映射为 HTTP 400

发送的生成参数：stop sequences 与 GenerateContent 相同在本地匹配；函数声明、Google 工具、temperature、topP、topK 与 seed 不发送。

视频设置的来源：

| 公开协议 | 字段 |
| --- | --- |
| Interactions | `response_format` 的 `{"type":"video","aspect_ratio","duration","resolution"}` 与 `generation_config.video_config.task` |
| Gemini API | `generationConfig.responseFormat` 的 `video.aspectRatio`、`video.duration`、`video.resolution` 与扩展字段 `generationConfig.videoConfig.task` |

- Interactions `response_modalities` 的 `video` 与 Gemini API `generationConfig.responseModalities` 的 `VIDEO` 等同于不带设置的视频输出格式
- `duration` 取 `"4s"`、`"4.5s"` 或秒数，宽高比与分辨率换成最接近的上游取值
- 无法解析的取值与未知任务返回 400

响应为 `[[<EVENT>...], <STATUS>?]`。

事件索引 10 为 content delta：

| field | 内容 | 映射为 |
| ---: | --- | --- |
| 1 | 正文 | text 事件 |
| 2 至 5 | 依次为图片、音频、文档与视频 `[<MIME 枚举>,"<BASE64>"]` | 媒体事件 |
| 6 | 思考摘要 | reasoning 事件 |

音频内容的 field 4 与 5 为采样率 Hz 与声道数，写入 PCM 的 MIME `audio/l16; rate=24000; channels=1`。

事件索引 19 为最终 interaction：

- 状态 `3` 产生 usage 与 `stop` 终态，状态 `4`、`5` 返回错误
- usage 索引 0、4、8、9 为输入、输出、思考与总 token，索引 1、3、5、7 为输入、缓存、输出与工具的按模态明细
- 明细的模态编号为 1 文本、2 图片、3 音频、4 视频，与 GenerateContent 用量的 3 视频、4 音频不同

事件列表后的 google.rpc 状态按 code 映射 HTTP 状态，额度 code 8 为 429；首个正文事件之前的错误进入换号与冷却，之后的错误以流内 error 结束。

媒体 MIME 枚举与官网前端相同，枚举为 `null` 或不在表中时取该类的默认 MIME：

| 字段 | 枚举 | 默认 |
| --- | --- | --- |
| 图片 field 2 | 1 png、2 jpeg、3 webp、4 heic、5 heif、7 gif、8 bmp、9 tiff | `image/jpeg` |
| 音频 field 3 | 1 wav、2 mp3、3 aiff、4 aac、5 ogg、6 flac、7 mpeg、8 m4a、9 l16、10 s16le、11 opus、12 alaw、13 mulaw | `audio/wav` |
| 文档 field 4 | 1 pdf | `application/pdf` |
| 视频 field 5 | 1 mp4、2 mpeg、3 mpg、4 mov、5 avi、6 x-flv、7 webm、8 wmv、9 3gpp | `video/mp4` |

### 后台 Interaction 任务

模型目录 field 79 的 kind 为 `1` 或 `2` 且 background 为真时，经 `CreateInteraction` 创建任务，再经 `GetInteractionStream` 按 interaction ID 读取任务的增量与终态；取流重接次数用完后以 `GetInteraction` 查询任务。

- kind `1` 为 agent，如 `deep-research-preview-04-2026`、`deep-research-max-preview-04-2026`、`antigravity-preview-09-2026`
- kind `2` 为模型，如被迁移账户的 `gemini-4-*`；`GENERATE_CONTENT_ACCOUNTS` 列出的账户上改经 `GenerateContent` 生成

三个 RPC 的 WAA proof 都位于 field 5：

- `CreateInteraction` 的 binding 为发送的 user/model 文本与内联附件 Base64 按内容顺序以空格连接，工具步骤不参与 binding
- `GetInteractionStream` 与 `GetInteraction` 的 binding 为 interaction ID

三个请求依次为：

```json
[null, 1, 1, <INTERACTION>, "<WAA_PROOF>", 1]
["<INTERACTION_ID>", 1, null, null, "<WAA_PROOF>", 1, "models/<MODEL_OR_AGENT>", 1]
["<INTERACTION_ID>", null, null, null, "<WAA_PROOF>", 1, "models/<MODEL_OR_AGENT>", 1]
```

`GetInteractionStream` 与 `GetInteraction` 末尾第 8 项为可选的 `used_hosted_project` 标志，仅在 `CreateInteraction` 响应 field 30 为真时发送 `1`，否则省略。

| interaction 索引 | 内容 |
| ---: | --- |
| 6 | system instruction |
| 7 | 工具列表，见下文 |
| 13 | `responseModalities`（模型目标且请求设置时） |
| 16 | 续接的上一轮 interaction ID |
| 17 | 模型目标（kind `2`）：`["models/<MODEL_ID>", <GENERATION_CONFIG>]`，保留 `models/` 前缀，配置见下文 |
| 18 | agent 目标（kind `1`），见下文 |
| 22 | 远程环境（agent）：field 1 源 `[[<类型>,"<源>","<目标>","<内容>","<编码>"]...]`（类型 gcs `2`、inline `3`、repository `4`），field 2 出站白名单 `[[["<域名>",[["<头>","<值>"]...],"<凭据>"]...]]`（有凭据时只发凭据），field 3 禁止出站 `1`，field 4 要更新的已有环境 ID；Antigravity 未设置环境时为 `[null,null,1]` |
| 23 | 只引用已有环境、不带源与网络设置时的环境 ID（agent） |
| 26 | step 列表，见下文 |
| 53 | `ResponseFormatList`（field 54）：`[[ResponseFormat...]]`；文本格式写 field 2 `TextResponseFormat` `[null,[<mimeType: 1=APPLICATION_JSON / 2=TEXT_PLAIN>, <Struct(schema)>?]]`，图片格式写 field 3 `ImageResponseFormat` `[null,null,[<mimeType: 1=JPEG / 2=PNG>?,nil,nil,nil,nil,<background: 1=AUTO / 2=TRANSPARENT / 3=OPAQUE>?]]`（仅有图片格式时置于 field 55 索引 54），视频输出聊天模型（`secondary_capability_code_14 && chat_model`）非编辑任务写 field 4 `VideoResponseFormat` `[null,null,null,<video>]` |

模型目标（kind `2`）的 `GENERATION_CONFIG`：

| 索引 | 参数 | 发送条件 | 取值 |
| ---: | --- | --- | --- |
| 0 | temperature | 能力码 `62` | |
| 1 | topP | 能力码 `23` | |
| 2 | seed | | |
| 5 | thinkingLevel | | MINIMAL=`1`、LOW=`2`、MEDIUM=`3`、HIGH=`4`、EXTRA_HIGH=`5` |
| 6 | thinkingSummaries | | `1` |
| 7 | maxOutputTokens | 能力码 `64` | |
| 12 | imageConfig | | `[aspectRatio, imageSize, nil, nil, task]`，task 取 `1`=upscale、`2`=svg_layering |
| 22 | 转写设置 | | 见“Gemini Transcribe”节 |
| 24 | videoTask | 视频输出聊天模型（`secondary_capability_code_14 && chat_model`） | |

模型目标（kind `2`）的 step 列表：

- 无 `previous_interaction_id` 时保留完整 user、model 与原生工具（field 4 `tool_call`、field 5 `tool_result`）多轮历史，并在请求前从本进程轮次缓存恢复模型轮思考签名
- 带思考签名的函数调用 step 之前为 field 3 思考 step `[null,null,["<签名>"]]`；每轮第一个调用没有签名时签名为 `skip_thought_signature_validator`（上游拒绝不带签名的函数调用历史）
- 图片内联发送，适用首字超时与备用请求，并在混合账户池中与 `GenerateContent` 互通轮次缓存

agent 目标（kind `1`）的 field 1 为 agent 名称（不含 `models/` 前缀）。Deep Research 为 `["<AGENT>", null, [<思考摘要>, <可视化>, <协作规划>]]`：思考摘要 `1` 为 auto、`2` 为 none，可视化 `2` 为 auto、`1` 为 off，协作规划开启时为 `true`、关闭时省略，默认 `[1,2]`。

field 79 InteractionConfig 的 field 6 给出默认模型的 agent（Antigravity）为 `["<AGENT>"]`，指定模型或 token 上限时 field 12 为 `["<MODEL>",null,null,null,null,null,<MAX_TOTAL_TOKENS>]`。公开 Interactions 的 `agent_config` 按官方取值写入这些位置。

工具列表依次为：

| 工具 | 写法 |
| --- | --- |
| 代码执行 | `[null,[]]` |
| 函数声明 | `[["<NAME>","<DESCRIPTION>",<PARAMETERS>]]` |
| Google 搜索 | `[null,null,null,null,null,<SEARCH_CONFIG>]` |
| URL 上下文 | `[null,null,[]]` |
| Google 地图 | `[null,null,null,null,null,null,null,[<返回小组件 token>?,<纬度>?,<经度>?]]` |
| Computer Use | `[null,null,null,[1,["<不使用的预置函数>"...]?]]` |
| MCP 服务器 | `[null,null,null,null,["<名称>","<网址>",[["<头>","<值>"]...]?,[[null,["<允许的工具>"...]]]?]]` |

- 函数声明的参数为 `google.protobuf.Value`
- `SEARCH_CONFIG` 仅网页搜索为 `[]`，网页加图片搜索为 `[[1,2]]`，仅图片搜索为 `[[2]]`

发送哪些工具：

- 模型目标只在请求声明工具且 `tool_choice` 不为 `none` 时发送对应工具
- agent 目标：Interactions 请求带 `tools` 时只用列出的工具，空列表时省略索引 7；其余请求在目录 field 82 默认开启的代码执行（9）、Google 搜索（12）与 URL 上下文（13）之上加入请求的工具；Deep Research 默认为搜索与 URL 上下文，Antigravity 另有代码执行
- 没有任何工具时省略索引 7
- File Search 与 agent 目标的 MCP 服务器、Computer Use、Google 地图在发送前返回 `400 INVALID_ARGUMENT`

agent 目标的 step 列表只包含用户内容：历史中的模型轮、服务端工具步骤、代码执行与函数调用不发送，其中的附件也不上传，相邻的用户内容合并为一个 step。公开 Interactions 以 `previous_interaction_id` 续接同一 agent 的后台任务时，索引 16 为该任务的 interaction ID，step 列表只有本次输入，请求固定使用创建该任务的账户。

`CreateInteraction` 响应索引 0 为 interaction ID，索引 29（field 30）为 `used_hosted_project` 布尔标志；为真时 `GetInteractionStream` 请求在 field 8（索引 7）回传 `1`（否则省略）。`GetInteractionStream` 除事件索引 10 的 content delta 文本（field 1）、媒体（field 2–5）、思考摘要（field 6）与引用（field 10）外，同时解码以下事件与终态：

| 事件 / 字段 | 内容 | 映射 |
| --- | --- | --- |
| event 索引 9（`step_start`）与 11（`step_end`） | 步骤类型（user/model/thought/tool_call/tool_result）与工具元信息 | 跟踪步骤状态并在 `step_end` 提交函数调用或服务端工具调用 |
| content delta field 7 | 思考签名 `["<BASE64>"]` | `EventThoughtSignature`（紧随函数调用时附带在调用上） |
| content delta field 11–14 | 函数参数 JSON 增量、代码执行/搜索/URL 上下文/地图/MCP 服务端工具调用与结果 | `EventToolCall`、`EventExecutableCode`、`EventCodeExecutionResult`、`EventServerToolCall`、`EventServerToolResponse`、`EventGrounding` |
| content delta field 10 | 注解 `[<起>,<止>,null,["<网址>","<标题>"],null,["<地点 ID>","<名称>","<网址>"],<WordInfo>]`，起止为所在步骤文字中的 UTF-8 字节位置 | 网址与地点为引用，WordInfo 为转写的时间与说话人 |
| 最终 interaction 状态 `2` / `3` | `requires_action` / `completed` | 输出用量（若有）与 `stop` 终态 |
| 最终 interaction 状态 `6` | `incomplete`（输出长度截断） | 输出用量（若有）与 `max_tokens` 终态 |
| 最终 interaction 状态 `4` / `5` | `failed`（读取 field 28 错误列表）/ `cancelled` | 502 `RPCError` |

模型目标的检索词、搜索入口、网页与地点引用合成一份与 GenerateContent 相同的 grounding metadata，在用量与终态之前输出；agent 目标的网页引用随到随发。

- 任务到达终态前 `GetInteractionStream` 断开时，与官网前端一样以同一 interaction ID 重签 WAA proof 重接，不重复触发 `CreateInteraction`，向调用方输出内容前后相同：
  - 重接的情况：RPC 码 `14 UNAVAILABLE` 与 `4 DEADLINE_EXCEEDED`（建流时的错误响应或流尾状态）、连接断开、正文结束而没有最终 interaction，以及取流持续满 1 分钟后的码 `16 UNAUTHENTICATED`；其余错误码不重接
  - 退避按指数增长：基准 `1s`、单次上限 `30s`、75%–100% 抖动；连续没有新进展时最多重接 5 次，其中码 `4` 与 `16` 合计最多 3 次；一次取流收到的事件多于以往时次数重新计算
  - 建流返回 HTTP `403` 且不是写明拒绝原因的确定性拒绝时，按任务刚创建尚未可见同样退避重接，最多 3 次
  - 重接的流从头重放，按步骤与类型核对已输出的文字、媒体、引用与工具事件，只输出没有输出过的部分；重放与已输出的内容不同时以断开时的错误结束
  - 重接次数用完后（建流 `403` 用完的除外）以 `GetInteraction` 查询同一任务：第一次立即发送，之后按同样的退避，最多 20 次；RPC 码 `14`、`4` 与连接断开时继续查询，连续失败超过 5 次或遇到其他错误时停止。没有等到终态时以最后一次取流的错误结束
  - `GetInteraction` 的响应就是 interaction：索引 1 为状态，索引 12 为用量，索引 25 为步骤列表。状态 `3` 与 `6` 时取最后一个用户步骤（step field 1）之后的模型输出（step field 2）：内容 field 1 为 `[文字, 注解列表]`，field 2 至 5 为媒体，注解与媒体和取流的增量同形。只输出没有输出过的正文、媒体与引用；没有正文或正文与已输出的不同时以最后一次取流的错误结束
  - 云端明确进入终态 `failed` / `cancelled` 时直接结束，不重接也不发送取消
- 生成请求的 context 在终态前取消（同步请求的客户端断开连接；公开后台模式下客户端断开不取消，经公开接口取消或删除该后台响应、取消该后台交互时取消）、本地命中 stop sequence 而任务未到终态、遇到不能重接的非终态错误或重接次数用完时，服务以 `["interactions/<INTERACTION_ID>", <1|null>, "models/<MODEL_OR_AGENT>"]`（按 JSPB 规则省略末尾空项）幂等发送 `CancelInteraction` 停止上游任务；取消在后台以同一账户发送，调用方释放账户租约后取得请求槽位，期限 1 分钟；返回 RPC 码 `5 NOT_FOUND`（任务刚创建尚未可见）且距首次发送不到 2 秒时，与官网前端一样按 `1s`、`2s` 退避重试（上限 `8s`）

### Build 代理

官网 Build 应用经宿主页调用 MakerSuite 代理 RPC 访问 Gemini API，免费账户在两个通道上计入同一模型的同一份每日请求次数。`UPSTREAM_CHANNELS` 启用 `build` 时，生成请求在 Build 通道上编码为 Gemini API JSON：

```json
["/v1beta/models/<MODEL_ID>:streamGenerateContent", "<GEMINI_API_JSON>", "<WAA_PROOF>"]
["/v1beta/models/<MODEL_ID>:generateContent", "<GEMINI_API_JSON>", "<WAA_PROOF>", "POST"]
```

前者发往 `ProxyStreamedCall`，后者发往 `ProxyUnaryCall`。WAA proof 位于 field 3，binding 为路径与请求体以空格连接后的 SHA-256。两个 RPC 的选择与权益头、模型目录、资格、调度与冷却、请求字段映射、响应解码、错误映射与未接入范围见 [Build 通道](build.md)。

Playground 目录没有的 embedding、Live 与实时音乐模型只经 Build：

| 能力 | Build 入口 |
| --- | --- |
| embedding | `ProxyUnaryCall` 调用 `:batchEmbedContents` |
| Playground 目录没有的模型的计数 | `ProxyUnaryCall` 调用 `:countTokens` |
| Live 与实时音乐 | 宿主页 WebChannel `v1/proxy:proxyBidiStreamedCall` 转发 Gemini Live JSON，每条消息为 `[路径, JSON, WAA proof]` |

### Live 与 Robotics WebSocket

`GET /v1/live` 与 `GET /v1/robotics/stream` 升级为 WebSocket，首个客户端帧为 setup，公开帧与事件见“Live 与 Robotics 公开帧”节。

两个入口都使用客户端提供的模型，并由实时模型目录的 `bidiGenerateContent` 方法选择账户；Build 目录以 `bidiGenerateMusic` 提供的模型（如 `lyria-realtime-exp`）为实时音乐会话。Playground 目录没有的 Live 与实时音乐模型经 Build 通道，帧与事件相同，wire 见 [Build 通道](build.md)。

上游握手、backchannel 就绪和 setup complete 共用 `INIT_TIMEOUT`，随后依次发送 `session_opened` 与 `setup_complete`。

上游 WebChannel 由握手、前向 POST、长轮询 backchannel 与 terminate 组成。握手 query 使用 `VER=8`、随机 `RID`、`CVER=22`、`X-HTTP-Session-Id=gsessionid` 与 `count=0`；响应 header 给出 gsessionid，首个控制 envelope 为：

```json
[[0,["c","<SID>","",8]]]
```

后续前向请求的 query 字段为 `VER`、`gsessionid`、`SID`、`RID`、`AID`、`zx`、`t`；form 字段依次为 `count=<N>`、`ofs=<OFFSET>`、`req0___data__` 至 `req<N-1>___data__`。

前向发送规则（与官网页面一致）：

- 客户端消息按到达顺序排队，最多 3 个前向 POST 同时在途，在途已满期间到达的消息合并进下一个 POST，每个 POST 最多 25 条，按 `RID` 顺序写入同一连接
- audio 与 image 帧入队即返回；text、tool_response、media_end 等待自身所在 POST 的 ACK
- 前向 POST 失败后，队列内与后续发送均返回该错误
- 成功响应是三个整数的 ACK 数组，三个槽只校验整数形状，第二槽与本地 RID、AID 或 ofs 无关
- 每个 POST 发出时 `RID` 加 1、`ofs` 加本次条数 N

backchannel 使用 `RID=rpc`、当前 SID、gsessionid 与 AID。每个网络帧为十进制长度、LF 和对应 JSON 文本，长度按 UTF-16 码元计数：

```text
<DECIMAL_UTF16_LENGTH><LF>
<JSON_TEXT>
```

JSON 根值包含 repeated `[serverAID,payload]` envelope：

- `serverAID <= currentAID` 的重复或乱序 envelope 直接跳过，继续处理同一帧内后续 envelope；其余 envelope 的 payload 解码成功并按顺序发布后，将 AID 提交为 `serverAID`
- 首次 backchannel 建立后的临时读取失败保留 SID、gsessionid 与已提交 AID 并重新连接；首次建立失败、协议终态、显式 close 或不可恢复错误进入关闭链
- 会话状态为 `new -> handshaking -> ready -> reconnecting -> ready`，关闭路径依次进入 `closing -> closed`

`tool_call` 事件携带单个函数调用；一条上游消息包含多个调用时按顺序发送多条事件。`tool_call_cancellation.tool_call_ids` 携带被取消的调用 ID。新的 `session_resumption.session_token` 原子替换上一枚 token；后续 setup 携带该 token 时绑定原账户恢复；本服务没有签发或已过期的 token 以参数错误结束（标准 Live 关闭码 1007），原因为会话恢复句柄不存在或已过期。

Live 纯文本与实时音乐使用模型 scope，Live 音频/图像和 Robotics 使用 `bidi-media:<modelID>` scope，经 Build 通道时 scope 前加 `build:`。上游 Code 7 通过 `error` 事件返回并结束当前连接，Code 13 以 HTTP 500 的 `error` 事件结束连接。

上游 Bidi 客户端 wire 使用六槽或七槽稀疏数组。setup 位于外层 field 7：

| setup JSON 索引 | protobuf field | 内容 |
| ---: | ---: | --- |
| 0 | 1 | `models/<MODEL_ID>` |
| 1 | 2 | generation configuration |
| 2 | 3 | 系统指令 `[[[null,"<TEXT>"]]]`，setup 带 `system_instruction` 时写入 |
| 3 | 4 | tools；函数声明为一个 Tool，`google_search` 为 Tool `[null,null,null,[]]` |
| 5 | 6 | RealtimeInputConfig `[automaticActivityDetection?, null, activityHandling?, turnCoverage?, interimTranscriptTimestampEnabled?]`；VAD 为 `[null, disabled?, startSensitivity?, prefixPaddingMs?, endSensitivity?, silenceDurationMs?]`，`activityHandling` 取 `1`（打断）或 `2`（不打断），`turnCoverage` 取 `1`（只含活动）、`2`（含全部输入）、`3`（含音频活动与全部视频），`interimTranscriptTimestampEnabled` 开启时为 `1`；均未设置时省略 |
| 6 | 7 | `[sessionToken]`；无 token 时 Live 对话、Robotics 与显式启用 `sessionResumption` 的实时转录为 `[]`，其余省略 |
| 7 | 8 | 上下文窗口压缩 `[trigger_tokens,[target_tokens]]`，对话模型默认 `[104857,[52428]]`；实时转录在请求指定时写入，实时翻译省略 |
| 9 | 10 | 输入音频转录参数 `AudioTranscriptionConfig`；空数组或按子索引写入 `sourceText`(3)、`wordTimestamp`(4)、`diarization`(5)、`customVocabulary`(6)、`languageCodes`(7)、`mode`(8) |
| 10 | 11 | 固定空数组 |
| 11 | 12 | ProactivityConfig `[proactiveAudio, proactiveVideo]`，开启的项为 `1`，只开 video 时为 `[null,1]`；都没有开启时省略 |
| 15 | 16 | timezone `[null,null,null,null,[zone]]` |

Live 对话与 Robotics 的 configuration 使用 18 槽数组：

| JSON 索引 | 内容 |
| ---: | --- |
| 14 | 输出 modalities；TEXT=`[1]`、AUDIO=`[3]` |
| 15 | Live SpeechConfig：`[[["<VOICE>"]], "<LANG>"?]`，默认 voice 取目录 field 89；`voice_` 或 `voicekey_` 开头的自定义声音为 `[[null,null,null,null,"<VOICE>"]]`；仅设 `language_code` 且无 voice 时为 `[null,"<LANG>"]` |
| 16 | thinking `[1,null,null,level]`；Live 取 setup `thinking_level`，省略时取模型目录的默认档位；Robotics 固定 High=`3` |
| 17 | MediaResolution：low=`1`、medium=`2`（默认）、high=`3` |
| 19 | enable_affective_dialog，开启时为 `1`，数组延长到 20 槽；未开启时省略 |

实时翻译模型不接受 MediaResolution，configuration 使用 31 槽：索引 13 为 `0`、14 为 `[3]`、30 为 TranslationConfig `[echoTargetLanguage 0/1, targetLanguageCode]`；选了 voice 时索引 15 为 `[[["<VOICE>"]],"<targetLanguageCode>"]`，默认不选。实时转录模型只接受 TEXT 输出，configuration 为 `[null×14,[1]]`，不带 voice。两者均不带 thinking。

上游在 serverContent 索引 5、6 返回输入与翻译文本，实时转录在索引 10 返回当前累计的临时输入转写，映射为 `interim_input_transcription`，音频结束后在索引 5 返回最终输入转写。

最小 setup 外层形状：

```json
[
  null, null, null, null, null, null,
  [
    "models/<MODEL_ID>",
    [null, null, null, null, null, null, null, null, null, null, null, null, null, null, [3], [[["Zephyr"]]], [1, null, null, 4], 2],
    null,
    null, null, null,
    [],
    [104857, [52428]],
    null,
    [],
    [],
    null, null, null, null,
    [null, null, null, null, ["Asia/Taipei"]]
  ]
]
```

后续客户端 wire：

| 公开帧 | 外层位置 | 子消息 |
| --- | --- | --- |
| `text` | index 2 / field 3 | realtime input index 4 保存文本 |
| `audio` | index 2 / field 3 | realtime input index 1 保存 `[mime,base64]` |
| `image` | index 2 / field 3 | realtime input index 3 保存 `[mime,base64]` |
| `media_end` | index 2 / field 3 | realtime input index 2 为 `1` |
| `tool_response` | index 3 / field 4 | 子消息 index 1 保存 repeated `[name,Struct,id,willContinue?]`，`will_continue` 为真时 index 3 为 `1` |
| `client_content` | index 1 / field 2 | 子消息 index 0 保存 repeated turn `[parts,role?]`，文本 part 为 `[null,text]`，内联媒体 part 为 `[null,null,[mime,base64]]`；index 1 为 `1` 表示 turn complete |
| `context_update` | index 8 / field 9 | 子消息 index 0 为工具更新（`[tools]`，空数组 `[]` 清空工具，缺省表示不更新），index 2 为系统指令 `[[[null,text]]]` |

setup 与每个后续客户端 wire 都在发送前把 fresh WAA proof 写入外层 index `5` / field `6`。snapshot binding 输入：

| wire | binding prompt |
| --- | --- |
| setup | `models/<MODEL_ID>`，随后依次追加系统指令与按声明顺序的每个 `name + " " + description`，各段以单个空格连接 |
| text、audio、image、media end | 空字符串 |
| tool response | 第一条 function response 的 call ID |
| client content | 各 turn 的文本与内联媒体 Base64 按 part 顺序以单个空格连接 |
| context update | 系统指令与按声明顺序的每个 `name + " " + description`，各段以单个空格连接 |

服务端业务 message 索引：

| JSON 索引 | 内容 |
| ---: | --- |
| 1 | setup complete |
| 2 | server content |
| 3 | tool calls |
| 4 | tool cancellation |
| 5 | usage raw |
| 6 | go away（子索引 `0` 为 `time_left` Duration `[seconds, nanos?]`，保留原始 `raw`） |
| 7 | session resumption |

服务端 message 的子结构：

| 位置 | 内容 |
| --- | --- |
| server content index `0/1/2/3/4/5/6` | model content、turn complete、interrupted、grounding metadata、generation complete、input transcription、output transcription |
| model content index `0` | repeated Part |
| transcription 子索引 `0/1/2/3` | text、finished、duration milliseconds、language code |
| message index `3` 的子索引 `1` | tool calls，每项为 `[name,Struct,id]` |
| message index `4` 的子索引 `0` | tool cancellation，值为 repeated call ID |
| session resumption 子索引 `0/1` | token 与 resumable |

- 对象状态错误形状为 `{"__sm__":{"status":[[[code,message]]]}}`，code 为 google.rpc.Code，不在下表中的 code 按协议证据错误结束
- 字符串 payload `"noop"`、`"close"`、`"stop"` 分别表示空操作、正常关闭与错误停止

状态 code 换算的 HTTP 状态：

| code | HTTP 状态 |
| --- | ---: |
| 3、9、11 | 400 |
| 16 | 401 |
| 7 | 403 |
| 5 | 404 |
| 6、10 | 409 |
| 8 | 429 |
| 2、13、15 | 500 |
| 12 | 501 |
| 14 | 503 |
| 4 | 504 |

- 没有输入约 2 分钟后上游以 code 10 与 `Session closed due to client inactivity.` 结束会话
- 实时翻译会话持续约 10 分钟时上游以 code 14 与 `The service is currently unavailable.` 结束会话
- 上游偶尔丢失进行中的会话：前向请求返回 HTTP 400 的 HTML 错误页，正文含 `Unknown SID`，后向长连接仍开着，只收到 `noop`；重发同一请求得到同样的结果

### Interactions Live 会话

目录带 Live 路由（能力 `live_route`）且 field 79 为流式 Interactions 路由的模型（如 `gemini-live-1`、全双工的 `gemini-live-duplex-1`）不列方法，官网 Live 页经 WebChannel `createInteractionBidiStream` 会话；服务为这类模型在目录中补上 `bidiGenerateContent`，Live 会话走同一条流。握手、前向合并发送与 backchannel 分帧与上一节相同，地址为 `https://webchannel-alkalimakersuite-pa.clients6.google.com/v1/createInteractionBidiStream`。

客户端消息只有 setup 带 WAA proof：

| 外层 field | 内容 |
| ---: | --- |
| 1 | setup `[model, systemInstruction?, voice?, tools?, thinkingLevel?]`：模型为 `models/<MODEL_ID>`；系统指令为纯文本；音色省略时取目录默认音色；工具为 Interactions Tool，函数声明 `[[name, description?, parametersValue?]]`，Google 搜索 `[null,null,null,null,null,[]]`；思考档位 minimal=`1`、low=`2`、medium=`3`、high=`4`，省略时取目录默认档位 |
| 2 | 实时音频或图像 `[mime, base64]`，音频 MIME 为 `audio/pcm`（16 kHz） |
| 3 | 实时文本 |
| 4 | WAA proof，binding 为模型、系统指令与音色以单个空格连接 |
| 5 | 函数响应 `[name, Struct, id]`，每条一个消息 |
| 8 | 内容轮 `[[part, ...]]`，文本 part `[text]`，内联媒体 part `[null,[mime,base64]]` |

官网默认设置的 `gemini-live-1` setup：

```json
[["models/gemini-live-1",null,"Fola",null,1],null,null,"<proof>"]
```

服务端业务消息每条只有一个字段，映射与官网前端把它转成 BidiGenerateContent 服务端消息的做法相同：

| 字段 | 内容 | 映射 |
| ---: | --- | --- |
| 1 | `[interactionId]` | setup complete |
| 2 | `["audio/pcm;rate=24000", base64]` | model turn 的 inlineData |
| 3 | 转写 `[text, final, source, null, transcriptId]`，source `1` 为用户、`2` 为模型 | 模型转写为 output transcription；用户最终转写为 input transcription，非最终为 interim input transcription；同一来源换了 transcriptId 且前一段不以空白结尾、本段不以空白或标点开头时在本段前补一个空格 |
| 4 | 思考文本 | `thought: true` 的文本 part |
| 5 | 状态 `[[code, message?]]` | code 非 0 为错误，否则为 generation complete 与 turn complete |
| 6 | 函数调用 `[name, Struct, id]` | tool call |
| 7 | grounding metadata | grounding |

- 上游在一轮回答结束时不发送状态消息：一轮从模型转写、思考文本或搜索来源开始，此后这三类消息与含非零样本的音频都算模型输出（全双工模型不说话时持续下发全零或低电平音频，它的音频不算）；没有等待中的函数调用时，模型输出停止 4 秒即发出 generation complete 与 turn complete，之后的模型输出属于新的一轮；上游发来状态消息时以它为准
- 模型转写的 transcriptId 在一次回答内相同，每次回答换新的：回答途中收到新的文本时，上游在 1 至 2 秒内停下原来的回答，接着在同一轮里以新的 transcriptId 回答新的文本
- 全双工模型（目录能力码 `99`）的 `clientContent` 与官网一样逐个 part 发送实时输入：媒体为 field 2，文本为 field 3

setup 只有上表五个字段，标准 Live、`/v1/live` 与 Live Interactions 三个入口的其余字段按下表处理：

| 字段 | 处理 |
| --- | --- |
| 模型、系统指令、音色、思考档位、函数声明、Google 搜索 | 照发 |
| 实时音频、图像、文本，`clientContent` 的 user 轮，函数响应 | 照发 |
| 创建时 `input`（`input_mode: "silent"`） | 写进系统指令 |
| `contextUpdate`、`interaction.update` | 重建会话 |
| `sessionResumption.handle`，重新连接同一 Live Interactions 会话 | 重建会话 |
| 手动语音检测与 `activityStart`、`activityEnd` | 服务转发 |
| `activityHandling: NO_INTERRUPTION` | 服务暂存音频 |
| `audioStreamEnd` | 补发 2 秒静音 |
| `clientContent` 的 `turnComplete: false` 批次 | 服务攒到 `true` 时一起发送 |
| `input.audio.stop` | 不发送 |
| `proactiveAudio: true`、默认的 `turnCoverage` 与 `activityHandling` | 接受 |
| `contextWindowCompression`、`sessionResumption` 空对象 | 接受，不发送 |
| 采样与输出参数（`temperature`、`topP`、`seed`、`maxOutputTokens` 等） | 接受，不发送 |
| `speechConfig.languageCode`、`speech_config.language` | 接受，不发送，记日志 |
| 转写的 `languageCodes`、`customVocabulary` 及同义字段 | 接受，不发送，记日志 |
| 自动语音检测的灵敏度、`prefixPaddingMs`、`silenceDurationMs` | 接受，不发送，记日志 |
| `mediaResolution` | 接受，不发送，记日志 |
| 手动语音检测同时带检测参数 | 参数错误 |
| 全双工模型的语音检测设置与 `activityHandling` | 参数错误 |
| `TEXT` 输出、`enableAffectiveDialog`、翻译、非默认 `turnCoverage` | 参数错误 |
| 转写的模式、说话人标注、时间戳 | 参数错误 |
| `proactiveVideo`、`replicatedVoiceConfig` | 参数错误 |
| 代码执行、网址上下文、地图等其他工具 | 参数错误 |

- 写进系统指令：已有对话追加在客户端系统指令之后，以 `Earlier conversation in this session, provided as context only; do not reply to it:` 引出，每轮一行 `User: …` 或 `Model: …`
- 重建会话：以更新后的系统指令与工具和此前的对话打开新的上游会话，新会话就绪后关闭原会话，客户端连接与事件流不中断。对话取自双方的最终转写与文本输入，每轮结束时保存；标准 Live 请求了 `sessionResumption` 时，每轮结束发出 `sessionResumptionUpdate`，`newHandle` 为这份对话的 ID，24 小时内可用于恢复
- 服务转发：手动语音检测下只发送 `activityStart` 与 `activityEnd` 之间的音频，`activityEnd` 后补发 2 秒 16 kHz 静音，由上游语音检测结束本轮
- 服务暂存音频：模型回答期间的用户音频不发给上游，回答结束时按顺序补发
- `audioStreamEnd` 补发的静音让上游语音检测处理已发送的音频
- 记日志：建连时服务日志写一行“Live 会话的这些设置在 AI Studio 网页通道上没有生效”，列出这些字段
- 参数错误写明字段与原因

## 7. 公开端点、状态映射与实现

| 协议 | 端点 |
| --- | --- |
| OpenAI Chat | `GET /v1/models`、`GET /v1/models/{id}`、`POST /v1/chat/completions` |
| OpenAI Responses | `POST /v1/responses`、`POST /v1/responses/input_tokens`、`POST /v1/responses/compact`、`GET /v1/responses/{id}`、`DELETE /v1/responses/{id}`、`GET /v1/responses/{id}/input_items`、`POST /v1/responses/{id}/cancel` |
| OpenAI Embeddings | `POST /v1/embeddings` |
| OpenAI 媒体 | `POST /v1/images/generations`、`POST /v1/images/edits`、`POST /v1/audio/speech`、`POST /v1/videos`、`GET /v1/videos`、`GET /v1/videos/{id}`、`DELETE /v1/videos/{id}`、`GET /v1/videos/{id}/content` |
| Anthropic | `POST /v1/messages`、`POST /v1/messages/count_tokens` |
| Gemini | `GET /v1beta/models`、`GET /v1beta/models/{model}`、`POST /v1beta/models/{model}:generateContent`、`:streamGenerateContent`、`:countTokens`、`:embedContent`、`:batchEmbedContents`、`:predict`、`:predictLongRunning`、`GET /v1beta/operations/{id}`、`GET /v1beta/models/{model}/operations/{id}`，`/v1` 前缀相同 |

`/v1/models`、`/v1/models/{id}` 与 `/v1/files` 系列由 OpenAI 与 Gemini 共用：请求带 `x-goog-api-key` 请求头或 `key` 查询参数且不带 `Authorization` 时按 Gemini 处理，其余按 OpenAI 处理；`POST /v1/models/{model}:<方法>`、`/v1/cachedContents`、`/v1/operations/{id}` 与 `POST /upload/v1/files` 只属于 Gemini。

各协议输出对象的字段顺序与官方输出相同：Gemini GenerateContent、模型、计数、文件与错误对象按 Gemini API 官方响应与 proto 字段号的顺序，Chat、Responses、Anthropic 与 OpenAI 其余资源按官方文档响应示例的顺序，Interactions 为 `type` 在前、其余按字母序；顺序表由官方响应与文档生成，内嵌于 `internal/api/field_order.json`，表中没有的字段排在已知字段之后并按字母序；File 与 CachedContent 资源按 proto 字段号的固定结构输出。

函数参数、元数据与 JSON Schema 等调用方数据保持原有顺序。

扩展端点：

| 协议 | 端点 |
| --- | --- |
| OpenAI 与 Anthropic 文件 | `POST /v1/files`、`GET /v1/files`、`GET /v1/files/{id}`、`GET /v1/files/{id}/content`、`DELETE /v1/files/{id}` |
| OpenAI 转录与翻译 | `POST /v1/audio/transcriptions`、`POST /v1/audio/translations` |
| 实时 WebSocket | `GET /v1/live`、`GET /v1/robotics/stream` |
| Gemini Live | `GET /ws/google.ai.generativelanguage.<版本>.GenerativeService.BidiGenerateContent`，版本为 `v1beta`、`v1alpha` 或 `v1` |
| Gemini Interactions | `POST /v1beta/interactions`、`GET /v1beta/interactions/{id}`、`DELETE /v1beta/interactions/{id}`、`POST /v1beta/interactions/{id}/cancel`，`/v1` 前缀相同 |
| Gemini 文件 | `POST /upload/v1beta/files`、`GET /v1beta/files`、`GET /v1beta/files/{id}`、`DELETE /v1beta/files/{id}` |
| Gemini 声音 | `GET /v1beta/voices`、`POST /v1beta/voices`、`POST /v1beta/voices:improvePrompt`、`GET /v1beta/voices/{id}`、`DELETE /v1beta/voices/{id}` |

动态路由的注册形状如下，端点表中的 `{id}` 表示对应资源标识：

```text
GET        /v1/models/{model...}
GET        /v1beta/models/{model...}
GET        /v1/responses/{response}
DELETE     /v1/responses/{response}
GET        /v1/responses/{response}/input_items
POST       /v1/responses/{response}/cancel
GET        /v1/files/{file}
GET        /v1/files/{file}/content
DELETE     /v1/files/{file}
GET        /v1/videos/{video}
DELETE     /v1/videos/{video}
GET        /v1/videos/{video}/content
POST       /v1beta/models/{action}
GET        /v1beta/operations/{operation}
GET/DELETE /v1/interactions/{id}
GET/DELETE /v1beta/interactions/{id}
POST       /v1/interactions/{id}/cancel
POST       /v1beta/interactions/{id}/cancel
GET/DELETE /v1beta/files/{file}
```

公开 `/v1` 与 `/v1beta` 的 API key 校验：

- 接受 `Authorization: Bearer`、`X-API-Key`、`X-Goog-API-Key` 或 `?key=`，任一来源与配置的 key 相同即通过
- 配置为空时关闭本地 API key 校验。此时 `Origin` 为 `null` 或非 localhost、非回环地址的 http/https 页面请求按 API key 错误拒绝：OpenAI 与 Anthropic 路由 401，Gemini 路由与官方相同（没有 key 为 403，带 key 为 400）；不带 `Origin` 的客户端与其他 scheme 照常处理

跨域与请求体：

- `/v1*`、`/upload/` 与 `/health` 响应允许任意 origin，并以 `Access-Control-Expose-Headers: *` 暴露响应头
- OPTIONS 预检跳过 API key 校验，允许 `GET/POST/PUT/PATCH/DELETE/OPTIONS`，`Access-Control-Allow-Headers` 回显请求的 `Access-Control-Request-Headers`
- `/v1*` 请求体上限约为 684 MiB，可容纳 Base64 编码的 512 MiB 文件
- 请求头 `Content-Encoding` 为 `gzip`、`x-gzip`、`zstd` 或它们以逗号相连（多个同名请求头按出现顺序相连）时按顺序解压请求体，解压后的正文同样受上限约束；无法解压返回 400，其他编码返回 415
- `/upload/v1beta/files` 使用相同的认证与请求体上限；可续传上传的分块请求发往 start 响应 `X-Goog-Upload-URL` 给出的地址，凭其中的 `upload_id` 鉴权，无需 API key

公开 `/v1`、`/v1beta` 与 `/upload/` 的请求带 `X-AIStudio-Account: <账户 ID>` 时，账户池只在该账户上选号，视频后台生成与可续传上传同样只用该账户；上游出错时返回该错误，不换到其他账户，账户冷却中的处理与只有这一个可用账户时相同；该账户仍受所用 key 的 `API_KEY_ACCOUNTS` 绑定限制，不受 `MODEL_ACCOUNTS` 限制。

账户不存在或不在本次请求可用的账户中时返回 400 `account_required`，错误写明该账户。以 `previous_interaction_id` 续接其他账户创建的 agent 后台任务时返回 400 `INVALID_ARGUMENT`。

`/api` 控制面的访问条件：

- `ADMIN_AUTH_ENABLED=false` 时，来源地址须为 loopback，`Host` 须为 localhost 或回环地址，且请求不带 `Forwarded`、`X-Forwarded-For` 与 `X-Real-IP` 头
- 开启登录后，通过管理员账号和密码签发的 Cookie 会话访问
- 管理请求执行 same-origin 校验并携带 `Cache-Control: no-store`：`Sec-Fetch-Site` 为 `same-origin` 时放行、为 `cross-site` 时拒绝，其余比较 `Origin` 与 `Host`

全部响应携带 `X-Frame-Options: DENY`、`Content-Security-Policy: frame-ancestors 'none'`、`X-Content-Type-Options: nosniff` 与 `Referrer-Policy: no-referrer`。`GET /health` 返回 `{"status":"ok"}`。

`POST /api/auth/login` 接受 `{"username":"<ADMIN_USERNAME>","password":"<ADMIN_PASSWORD>","remember":false}`，成功返回 `{"enabled":true,"authenticated":true,"username":"<ADMIN_USERNAME>"}`：

- 会话 Cookie 为 `aistudio_admin`，Path 为 `/api`，请求带 `X-Forwarded-Prefix` 时为该前缀下的 `/api`，使用 HttpOnly、SameSite=Strict；HTTPS 或代理设置 `X-Forwarded-Proto: https` 时附带 Secure
- 有效期 12 小时；`remember` 为 `true` 时有效期 30 天，会话写入 `runtime/admin-sessions.json`，管理进程重启后保留，管理员账号或密码变化后失效
- 登录失败返回 401，同一来源一分钟内连续失败 5 次后返回 429 与 `Retry-After: 60`

`GET /api/auth/session` 返回相同的状态结构，未登录时账号为空。`POST /api/auth/logout` 返回 204，撤销当前会话并取消关联管理请求。

| 控制能力 | 端点 |
| --- | --- |
| 管理登录 | `GET /api/auth/session`、`POST /api/auth/login`、`POST /api/auth/logout` |
| 状态与模型 | `GET /api/status`、`GET /api/models` |
| 生成服务 | `POST /api/control/start`、`POST /api/control/stop` |
| 账户 | `GET /api/accounts`、`GET /api/accounts/exits`、`POST /api/accounts`、`GET/POST /api/accounts/import/chrome`、`GET /api/accounts/import/browsers`、`POST /api/accounts/import/cookies/discover`、`POST /api/accounts/import/cookies`、`PUT /api/accounts/{id}`、`PUT /api/accounts/{id}/state`、`DELETE /api/accounts/{id}` |
| 账户任务 | `GET /api/accounts/tasks`、`DELETE /api/accounts/tasks/{id}` |
| 账户认证与刷新 | `POST /api/accounts/{id}/login`、`POST /api/accounts/{id}/refresh`、`POST /api/accounts/refresh`、`GET /api/login-view/{view}`（WebSocket） |
| 远程配对 | `GET /api/pairing`、`POST /api/pairing`、`POST /api/pairing/accounts`、`PUT /api/pairing/accounts/{account}/cookies` |
| 配置 | `GET /api/config`、`PUT /api/config`、`GET /api/first-event-latency` |
| 冷却与请求 | `GET /api/cooldowns`、`DELETE /api/accounts/{id}/cooldowns/{scope}`、`GET /api/requests`、`POST /api/requests/{id}/cancel` |
| 用量与正文 | `GET /api/usage`、`GET /api/usage/pairs`、`GET /api/usage/quotas`、`GET /api/usage/records`、`GET /api/usage/records.csv`、`GET /api/requests/{id}/body` |
| 日志与事件 | `DELETE /api/logs`、`GET /api/events` |
| 对话库 | `GET /api/prompts`、`GET/PUT/PATCH/DELETE /api/prompts/{id}`、`POST /api/prompts/{id}/copy`、`POST /api/prompts/title`、`GET /api/prompts/system-instructions`、`PUT/DELETE /api/prompts/system-instructions/{id}` |
| 视频 token | `POST /api/video-tokens` |
| 运行环境 | `POST /api/camoufox/download`、`GET /api/paths`、`POST /api/paths/pick`、`GET /api/update`、`POST /api/update` |

管理 API 使用 DTO（data transfer object）表示请求、响应和事件对象。端点结果：

| 端点 | 成功状态 | body |
| --- | ---: | --- |
| `GET /api/status` | 200 | `AdminStatus` |
| `GET /api/models` | 200 | `{"models":[Model,...]}` |
| `GET /api/accounts` | 200 | `{"accounts":[AdminAccount,...]}` |
| `GET /api/accounts/exits` | 200 | `{"exits":[AccountExit,...]}` |
| `POST /api/accounts` | 202 | `{"task":AccountTask}` |
| `GET /api/accounts/import/chrome` | 200 | `{"profiles":[ChromeImportProfile,...]}` |
| `POST /api/accounts/import/chrome` | 202 | `{"task":AccountTask}` |
| `GET /api/accounts/import/browsers` | 200 | `{"browsers":[CookieBrowser,...]}` |
| `POST /api/accounts/import/cookies/discover` | 200 | `{"accounts":[CookieBrowser,...]}` |
| `POST /api/accounts/import/cookies` | 202 | `{"task":AccountTask}` |
| `GET /api/accounts/tasks` | 200 | `{"tasks":[AccountTask,...]}` |
| `DELETE /api/accounts/tasks/{id}` | 204 | 空 body |
| `GET /api/pairing` | 200 | `PairingToken` |
| `POST /api/pairing` | 201 | `PairingToken` |
| `POST /api/pairing/accounts` | 201 | `{"account":AdminAccount,"renewal_token":"<续签凭据>"}` |
| `PUT /api/pairing/accounts/{account}/cookies` | 200 | `{"account":AdminAccount}` |
| `PUT /api/accounts/{id}` | 200 | `{"account":AdminAccount}` |
| `PUT /api/accounts/{id}/state` | 200 | `{"account":AdminAccount}` |
| `POST /api/accounts/{id}/login` | 202 | `{"task":AccountTask}` |
| `POST /api/accounts/{id}/refresh` | 200 | `AccountRefresh` |
| `POST /api/accounts/refresh` | 202 | `{"task":AccountTask}` |
| `DELETE /api/accounts/{id}` | 204 | 空 body |
| `POST /api/control/start`、`stop` | 200 | `AdminStatus` |
| `GET /api/config`、`PUT /api/config` | 200 | `RuntimeConfig` |
| `GET /api/first-event-latency` | 200 | `{"latencies":[FirstEventLatency,...]}` |
| `GET /api/cooldowns` | 200 | `{"cooldowns":[AdminCooldown,...]}` |
| `GET /api/requests` | 200 | `{"requests":[AdminRequest,...]}` |
| `POST /api/requests/{id}/cancel` | 204 | 空 body |
| `GET /api/usage` | 200 | `UsageReport` |
| `GET /api/usage/pairs` | 200 | `{pairs:[UsagePair]}` |
| `GET /api/usage/quotas` | 200 | `QuotaReport` |
| `GET /api/usage/records` | 200 | `UsageRecordPage` |
| `GET /api/usage/records.csv` | 200 | 带 UTF-8 BOM 的 CSV 附件 |
| `GET /api/requests/{id}/body` | 200 | `RequestBody` |
| `DELETE /api/logs` | 204 | 空 body |
| `DELETE /api/accounts/{id}/cooldowns/{scope}` | 204 | 空 body |
| `GET /api/prompts` | 200 | `{"prompts":[PromptSummary,...],"next_page_token"?}` |
| `GET /api/prompts/{id}` | 200 | `Prompt` |
| `PUT /api/prompts/{id}`、`PATCH /api/prompts/{id}`、`POST /api/prompts/{id}/copy` | 200 | `PromptSummary` |
| `DELETE /api/prompts/{id}` | 204 | 空 body |
| `POST /api/prompts/title` | 200 | `{"title":"<标题>"}` |
| `GET /api/prompts/system-instructions` | 200 | `{"presets":[SystemInstructionPreset,...]}` |
| `PUT/DELETE /api/prompts/system-instructions/{id}` | 204 | 空 body |
| `POST /api/video-tokens` | 200 | `{"totalTokens":<INT>}` |
| `POST /api/camoufox/download` | 200 | `AdminStatus` |
| `GET /api/paths` | 200 | `PathListing` |
| `POST /api/paths/pick` | 200 | `{ "path": string }` |
| `GET /api/update` | 200 | `UpdateStatus` |
| `POST /api/update` | 202 | `UpdateStatus` |
| `GET /api/events` | 200 SSE | `{"type":"<TYPE>","data":<DTO>}` |

- `POST /api/pairing/accounts` 的令牌无效或过期时返回 401 `pairing_token_invalid`，账户已存在时返回 409 `account_exists`
- `PUT /api/pairing/accounts/{account}/cookies` 的续签凭据与该账户不符时返回 401 `pairing_renewal_invalid`，账户不存在时返回 404 `account_not_found`，Cookie 无法生成 SAPISID 授权时返回 400 `invalid_account`
- 一份 Cookie 可包含同一浏览器中多个 Google 账户的会话，第 N 个会话对应官网 `/u/N/` 与请求头 `X-Goog-AuthUser: N`：
  - `POST /api/accounts/import/cookies/discover` 从 u/0 起依次打开各会话的对话页，列出每个会话登录的账户
  - `GET /api/accounts/import/browsers` 为每个浏览器的每个会话各列一项，查询参数 `proxy` 为识别账户的请求出口，省略时用默认出口
  - `POST /api/accounts/import/cookies` 中每项的 `auth_user` 选择导入的会话，省略时为 0；`email` 为识别会话时列出的邮箱，作为导入账户的邮箱，为空时按该会话的对话页识别
  - 账户的 `auth_user` 写入 `account.json`，运行时以 `/u/N/` 页面与 `X-Goog-AuthUser: N` 访问官网；浏览器重新登录后为 0
- 添加、导入、重新登录与刷新账户在账户任务中运行：
  - 请求解析 body 后返回 202 与任务；任务在服务端运行到结束，请求结束或管理页面关闭时继续
  - 任务中的账户同时处理；单个账户失败时在该项记下错误码与原因，其他账户照常处理
  - `POST /api/accounts/refresh` 以 `{"ids":[账户 ID,...]}` 刷新所列账户，任务的 `kind` 为 `refresh`，各项的 `label` 为账户 ID；同时刷新 4 个账户，其余以 `pending` 排队
  - 错误码：Cookie 无法解析或缺少登录 Cookie 为 `invalid_cookies`，调试地址连接或读取失败为 `cdp_unavailable`，账户目录已存在而账户不在列表中时为 `account_exists`
  - 导入或浏览器登录得到账户列表中已有的账户时，就地替换它的认证状态，保留文件资源绑定
  - 有账户失败时任务以 `failed` 结束，否则为 `done`
  - 结束的任务保留到 `DELETE /api/accounts/tasks/{id}` 关闭；对进行中的任务调用它会取消任务，任务不存在时返回 404 `task_not_found`
  - 任务列表变化时 `GET /api/events` 推送 `account_tasks` 事件，连接建立时先推送当前列表
- `GET /api/pairing` 返回仍在有效期内的配对令牌，没有时返回 404 `pairing_token_missing`；`POST /api/pairing` 签发新令牌，此前的令牌随之失效
- `GET /api/usage/quotas` 按太平洋配额日汇总用量与限额：
  - `models` 为各模型的历史、当日与滚动近一小时的上游成功调用次数与输入 token，与 `GET /api/usage/pairs?attempts=1` 同一口径
  - `limits` 为各账号撞到每日限额的记录：`tier` 是撞限时的权益档位，`requests` 是报文写明的次数上限，`input_tokens` 是撞到 Token 上限当日的输入用量
  - `limits` 包含每个模型最近 14 个有撞限的配额日以内、不早于 30 天的全部记录；更早的记录只取各账号最近一次的次数上限与 Token 上限，`old` 为 true
  - `searches` 为各账号当日的 Google 搜索用量：`requests` 是声明了搜索的上游成功调用次数，`limit` 是撞限报文给出的每日上限，没有撞过时为 0
- `GET /api/requests/{id}/body` 在没有保存正文时返回 404 `request_body_not_found`
- `DELETE /api/accounts/{id}/cooldowns/{scope}` 删除账户 `runtime-state.json` 中该 scope 的冷却（`*` 为全局冷却，其余为 `ModelAccessKey` 的值），scope 没有冷却时同样返回 204；之后推送 `cooldowns` 与 `accounts` 事件；账户不存在时返回 404 `account_not_found`
- 对话库保存管理页 Playground 的对话与系统指令预设：
  - `GET /api/prompts` 按更新时间倒序返回，`page_size` 为正整数，省略时返回 `page_token` 之后的全部；`page_size` 无效或 `page_token` 无法解析时返回 400 `invalid_request`
  - `PUT /api/prompts/{id}` 新建或覆盖对话，body 为 `{title,model,description,turns?,tokens?,data}`，`data` 必须是 JSON object；ID 为 1–64 个字母、数字、`-` 或 `_`，否则返回 400 `invalid_prompt_id`
  - `PATCH /api/prompts/{id}` 以 `{title,description}` 只改标题与描述；`POST /api/prompts/{id}/copy` 以 `{id,title}` 复制为新对话，新 ID 规则同上
  - 读取、改名、复制与删除不存在的对话返回 404 `prompt_not_found`；存储读写失败返回 500 `prompt_store_failed`
  - `POST /api/prompts/title` 以 `{model,prompt,answer}` 经 `GenerateTitle` 生成对话标题，生成服务不支持时返回 501 `title_unavailable`，上游错误按管理错误返回
  - `PUT /api/prompts/system-instructions/{id}` 以 `{title,text}` 新建或改写预设，`DELETE` 删除预设
- `POST /api/video-tokens` 以 `{model,file,videoMetadata?:{startOffset?,endOffset?,fps?}}` 统计已上传视频按视频设置抽帧后的 token 数，与官网视频附件一样调用 `StreamExtractVideoFrames`；`file` 为 Gemini 文件名 `files/<id>` 或文件 URI；缺少 `model` 或 `file` 时返回 400 `invalid_argument`，文件不存在时返回 404 `not_found`
- `POST /api/camoufox/download` 在后台重新开始下载 Camoufox，并返回当前 `AdminStatus`
- `GET /api/paths?path=<路径>` 列出服务所在机器上该路径（不存在时取最近的已存在上级目录）中名称不以点开头的目录与 `storage-state.json` 文件，目录在前、按名称排序；省略 `path` 时从工作目录开始，`path=roots` 或上级目录都不存在时返回文件系统根（Windows 为存在的盘符，其余系统为 `/`），此时 `path` 为空；`parent` 为上级目录，已在根时为 `roots`
- `POST /api/paths/pick?path=<路径>` 在桌面版以系统对话框选择账户目录，对话框从该路径或其最近的已存在上级目录打开，返回选中的路径，用户取消时 `path` 为空串；对话框只选择目录；命令行版返回 404，管理页在浏览器中使用页内选择器
- `GET /api/update` 返回当前版本与 GitHub 最新发行版本，`refresh=1` 时重新读取；`mode` 为 `managed`（由 `managed_by` 管理）、`development`（非正式版本号）、`container`（容器内运行）或 `binary`（原地替换可执行文件）
- `POST /api/update` 开始在线更新并返回 202；`progress.stage` 依次为 `download`、`install`、`restart`；由外部管理、当前运行方式不支持在线更新、更新正在进行或已是最新版本时返回 409
- `POST /api/accounts` 与 `POST /api/accounts/{id}/login` 的 body 可带 `view`，即管理页面为本次登录生成的登录窗口 ID；`POST /api/accounts/{id}/login` 也接受空 body。服务器没有图形界面，或请求来自非回环地址、带 `Forwarded`、`X-Forwarded-For` 或 `X-Real-IP` 时，登录画面经同一 ID 的 `GET /api/login-view/{view}` 传递，任务的 `view` 为该 ID；登录窗口断开后以同一 ID 重新连接，继续显示当前画面
- `GET /api/login-view/{view}` 的 WebSocket 消息，坐标与宽高为页面 CSS 像素，`key` 为 `KeyboardEvent.key`：
  - 服务端推送 `{"type":"status","status":"starting|waiting|saving"}`
  - 服务端推送 `{"type":"dialog","dialog":{"kind","message","value"}|null}`
  - 服务端推送 `{"type":"frame","context","url","title","width","height","scale"}`，后面紧跟一条 JPEG 二进制消息
  - 客户端发送 `{"type":"pointer","action":"move|down|up","x","y","button","context"}`、`{"type":"wheel","x","y","dx","dy","context"}`、`{"type":"key","action":"down|up","key","context"}`、`{"type":"text","text","context"}` 与 `{"type":"dialog","accept","text"}`

管理 DTO 字段：

| DTO | 字段 |
| --- | --- |
| `AdminStatus` | `state`、`running`、`ready`、`version`、`active_requests`、`accounts`、`camoufox`、`chrome_import`、`android`、可选 `transition`、可选 `transition_since`、`time` |
| `AdminAccountCounts` | `total`、`ready`、`busy`、`cooldown`、`auth_required` |
| `AdminCamoufox` | `ready`、`preparing`、可选 `download`（`received`、`total`）、可选 `error` |
| `AdminAccount` | `id`、`label`、`enabled`、`state`、`proxy`、`egress`、`locale`、`timezone`、`models`、`callable_models`、`benefit_tier`、`message`、`active_requests`、可选 `pairing_renewed_at`、可选 `transition`、可选 `transition_step`、可选 `transition_index`、可选 `transition_total`、可选 `transition_since`、可选 `catalog_error` |
| `PromptSummary` | `id`、`title`、`model`、`description`、`created_at`、`updated_at`、可选 `turns`、`tokens` |
| `Prompt` | `PromptSummary` 的字段与 `data` |
| `SystemInstructionPreset` | `id`、`title`、`text` |
| `PathListing` | `path`、`parent`、`entries`（每项 `name`、`path`、`dir`） |
| `UpdateStatus` | `current`、可选 `latest`、`available`、`mode`、可选 `managed_by`、`notes`、`url`、`published_at`、`checked_at`、`error`、`updating`、可选 `progress`（`stage`、`downloaded`、`total`）、`log_dir`（服务日志目录的绝对路径） |
| `AccountExit` | `proxy`（账户出口代理，空为直连）、可选 `ip`、`country`、`timezone`、`locale`、`error`（查询失败的原因） |
| `AccountCreateInput` | `proxy`、`locale`、`timezone` |
| `AccountInput` | `label`、`enabled`、`proxy`、`locale`、`timezone` |
| `ChromeImportProfile` | `id`、`profile`、`display_name`、`email`、`restricted` |
| `AccountRefresh` | `account`、`previous_tier`、`tier`、`previous_models`、`models` |
| `ChromeImportInput` | `accounts`（每项 `id` 与 `email`）、`proxy`、`locale`、`timezone` |
| `CookieImportInput` | `cookies`、`proxy`（识别 Cookie 中的账户时提交） |
| `CookieAccountsInput` | `items`（每项 `email`、`cookies` 或 `cdp`、可选 `auth_user`：Cookie 中的会话序号 0–9，默认 0）、`proxy`、`locale`、`timezone` |
| `AccountTask` | `id`、`kind`（`login`、`relogin`、`chrome`、`cookies`、`browser`）、可选 `view`、`state`（`running`、`done`、`failed`）、`items`、`started_at` |
| `AccountTaskItem` | `label`（账户邮箱，浏览器登录完成前为空）、`state`（`pending`、`running`、`done`、`failed`）、可选 `step`（处理中的账户当前的步骤：`login` 等待登录、`reading` 读取浏览器里的登录状态、`checking` 检查 AI Studio 访问、`saving` 保存账户）、可选 `code`、`error` |
| `CookieBrowser` | `address`、`browser`、`email`、`auth_user`、`imported`、`signed_out`、`error`、`restricted`、`device_bound`、`sign_in_required` |
| `PairingToken` | `token`、`expires_at` |
| `AccountStateInput` | `label`、`locale`、`timezone`、`storage_state`、可选 `auth_user`（默认 0）、可选 `fingerprint` |
| `AdminCooldown` | `account_id`、`account_label`、`model_id`、`until`、可选 `reason` |
| `AdminRequest` | `id`、`model`、`account_id`、`account_label`、可选 `channel`、`state`、`started_at`、可选 `sent_at`（最近一次取得账户发往上游的时刻）与 `last_data_at`（最近一次收到上游输出的时刻，输出期间至多每秒更新一次） |
| `AdminLog` | `time`、`level`、`source`、`message`、`event`；带字段的事件携带 `fields`，分阶段运行事件携带 `stage`；请求事件携带 `request`，包含 `id`、`state`、HTTP `status`、`model`、`duration_ms`、`tool_calls`、`usage` 与诊断字段，字段口径见 [logging.md](logging.md) |
| `AdminEvent` | `type`、`data` |
| `UsageLatency` | `avg_ms`、`p50_ms`、`p95_ms`、`p99_ms` |
| `UsageStats` | `requests`、`succeeded`、`failed`、`canceled`、`rate_limited`、`input_tokens`、`cached_tokens`、`reasoning_tokens`、`reply_tokens`、`total_tokens`、`duration`、`first_event`、`queue_avg_ms`、可选 `last_at`、`searches` |
| `UsageReport` | `from`、`to`、`bucket_seconds`、`generated_at`、可选 `latest_at`、`totals`、`previous`、`recent`、`cost`、`previous_cost`、`unpriced_models`、`buckets`、`stack_by`、`series`、`groups`、`options` |
| `UsagePair` | `account`、`model` 与 `UsageStats` 的字段 |
| `UsageRecord` | `id`、`time`、`protocol`、`path`、`model`、`account`、`channel`、`status`、`state`、`duration_ms`、`first_event_ms`、`queue_ms`、`proof_ms`、`proof_phases`（`lock_ms`、`interaction_ms`、`refresh_ms`、`compute_ms`、可选 `settings_skipped`：空闲时间不够而没有做的界面操作步数）、`input_tokens`、`cached_tokens`、`reasoning_tokens`、`reply_tokens`、`total_tokens`、`tool_calls`、`error`、`attempts`、`has_body` |
| `UsageRecordPage` | `items`、可选 `next_cursor` |
| `RequestAttempt` | `account`、可选 `tier`（尝试时账户的权益档位）、可选 `model`、`channel`、`error`、`duration_ms`、可选 `hedge`、`superseded` |
| `FirstEventLatency` | `model`、`channel`、`samples`、`p95_ms` |
| `RequestBody` | `id`、`time`、`request`、`request_size`、`response`、`response_size` |

- `AdminStatus.transition` 是生成服务进行中的启动或停止步骤；`transition` 为停止步骤时清理还在进行，与 `state` 无关：
  - 启动为 `probe_proxies`（检测代理池）、`wait_camoufox`（等待 Camoufox 下载）、`wait_catalog`（等待首个账户读取模型目录）、`start_prewarm`（开始预热 Worker）
  - 停止为 `cancel_requests`（停止在途请求）、`wait_catalog_stop`（等待模型目录同步停止）、`close_workers`（关闭 Worker）
- `transition_since` 是进入该步骤的时刻，步骤变化时推送 `status` 事件
- `time` 是生成这份状态的服务端时刻，管理页以它与本机时钟的差换算各阶段的已用时间
- `AdminStatus.state` 为 `STOPPED`、`LAUNCHING` 或 `RUNNING`；`running` 只在 `RUNNING` 为 true；`ready` 要求 `RUNNING` 且至少一个账户处于 ready 或 busy；`version` 来自构建信息；`active_requests` 是当前进程请求注册表数量；`camoufox.ready` 表示本机已有所需版本的 Camoufox，下载进行时 `camoufox.download` 给出已收与总字节，续传时已收字节包含已下载部分，总字节未知时为 0
- `chrome_import` 表示当前构建能否从本机 Chrome 导入账户（Windows amd64 为 true），管理页据此显示 Chrome 导入
- `android` 表示程序是安卓版；管理页经本机地址打开时据此每 3 秒请求一次 `/health`，4 秒没有回应时说明手机系统暂停了 Termux
- `AdminAccount.message` 保存当前状态原因，`models` 是该账户实时目录 ID，`callable_models` 是该账户按选号的同一判定可以调用的模型 ID（按账户权益与方法、`MODEL_ACCOUNTS` 绑定的账户、`BUILD_CHAT_ACCOUNTS` 的 `-build` 专用账户、`MODEL_CHANNELS` 限定的通道与已启用的通道判断，不看账户的启用、状态与冷却，没有目录时为空数组），管理页的号池额度按它计数，`egress` 是账户实际使用的出口代理（账户固定代理或代理池绑定的代理，都没有时为空），管理页按它分组显示账户出口
- `until` 与 `started_at` 使用 RFC 3339 JSON time

`GET /api/usage` 的参数：

| 参数 | 含义 |
| --- | --- |
| `from`、`to` | 必填，RFC 3339 时间 |
| `tz` | IANA 时区，默认 UTC |
| `bucket` | 分桶秒数 `60`、`300`、`900`、`3600`、`86400`，或 `auto` |
| `model`、`account`、`channel`、`protocol`、`state`、`api_key` | 维度筛选，逗号分隔多个取值 |
| `stack` | `series` 的堆叠维度，默认 `model` |

- 统计区间为 `[from, to)`，长度不超过 93 天，分桶数不超过 1500
- `tz` 决定按天分桶的自然日与分钟、小时分桶的对齐
- 同一维度的多个取值为或，不同维度之间为且
- `stack` 取上述六个筛选维度之一
- `api_key` 的取值是请求所用 API key 的标识：`••••` 加 key 的末 4 个字符，不足 8 个字符的 key 只显示后一半；末几位相同的 key 记为同一个标识；没有配置 key 时为空

`auto` 按范围长度选择粒度：

| 范围长度 | 分桶粒度 |
| --- | --- |
| 2 小时以内 | 1 分钟 |
| 12 小时以内 | 5 分钟 |
| 8 天以内 | 1 小时 |
| 更长 | 1 天 |

- `buckets` 从包含 `from` 的对齐分桶开始，空分桶补零
- `previous` 是紧邻 `from` 之前的等长周期；`recent` 统计最近 5 分钟
- `succeeded` 包含 `completed`、`tool_calls`、`limited` 与 `blocked`；`rate_limited` 是 HTTP 429 的失败数；`searches` 是上游响应带有 Google 搜索依据的请求数
- `duration` 与 `first_event` 只统计成功请求，分位数相对误差约 0.5%
- `groups` 按 `model`、`account`、`channel`、`protocol`、`state`、`api_key` 与 HTTP 状态码 `status` 列出全部取值；`model` 与 `account` 的每一项另有 `upstream`（`calls`、`succeeded`、`failed`、`canceled`），按每次实际发往上游的生成调用统计，换号前失败与对冲落败的调用记在各自所用的账户下，只有这类调用的账户也列出，其请求数为 0；`series` 取请求数前 8 的取值，其余合并为 `other: true` 的一组
- `options` 列出范围内出现过的维度取值，不受筛选影响
- `latest_at` 是账本中最新一条记录的完成时间

`cost`、`previous_cost` 与每个分桶的 `cost` 是按 Gemini API 与 Vertex AI 公布的当前文本单价估算的美元费用：

```text
未命中缓存的输入 token × 输入单价 + 缓存命中 token × 缓存单价 +（推理 + 回复）token × 输出单价
```

- 按提示长度分档的模型按每个请求的输入 token 选档
- 单价表只含文本生成模型，图片、音频、视频、语音与嵌入模型计为 0
- `unpriced_models` 按名称列出范围内有 token 但没有单价的模型
- `api_key_cost` 按 `api_key` 取值列出 `cost` 的拆分

`GET /api/usage/pairs` 接受同样的 `from`、`to` 与维度筛选，返回范围内账户与模型的组合，按请求数降序、账户与模型升序排列，管理页的用量排名展开一行时以该行取值作为筛选读取。

`GET /api/usage/records` 与 `records.csv` 接受同样的 `from`、`to` 与维度筛选，另有 `status`（HTTP 状态码）与 `q`（匹配请求 ID、账户、模型、模型组或错误文本的子串，不区分大小写）。记录按完成时间与 ID 倒序；`limit` 为 1 到 200，默认 50；`next_cursor` 原样传回 `cursor` 读取更早的一页。

`attempts` 列出本次请求在最终结果之前未成功的上游尝试（`account`、`channel`、`error`、`duration_ms`）。CSV 导出范围内全部符合条件的记录，以 `=`、`+`、`-`、`@`、制表符或回车开头的文本加单引号前缀。

Chrome 导入列表按 `Preferences.account_info` 中的 Gaia ID 与邮箱逐个列出账号，同一 Profile 可以包含多个账号，同一邮箱只列出一次。`ChromeImportProfile.id` 为 `<Profile>/<Gaia ID>`；导入读取 `token_service` 中 service 为 `AccountId-<Gaia ID>` 的凭据。管理页列表默认不勾选，并提供全选。CLI 的 `--profile` 导入该 Profile 下的全部账号，交互编号对应单个账号。

`POST /api/pairing` 需要管理会话，签发 10 分钟内有效的配对令牌；再次签发使上一令牌失效。服务只在内存中保存令牌的摘要，管理进程重启后令牌失效。

`POST /api/pairing/accounts` 凭 `Authorization: Bearer <token>` 导入一个账户，跳过管理会话、loopback 与 same-origin 检查：

- 令牌有效期内可多次调用；body 上限 1 MiB
- `AccountStateInput.storage_state` 必须能生成 SAPISID 授权；邮箱取认证扩展中的来源邮箱，没有时取 `label`
- `fingerprint` 是隔离登录生成的 `camoufox-fingerprint.json` 内容
- 配对导入的账户使用服务端默认代理
- 上传成功的响应带该账户专属的 `renewal_token`，服务只在账户目录的 `pairing-renewal.json` 保存它的 SHA-256

`PUT /api/pairing/accounts/{account}/cookies` 凭 `Authorization: Bearer <renewal_token>` 续签，同样跳过管理会话：

- body 为 `{"cookies":[StateCookie,...]}`（上限 1 MiB），替换该账户认证状态中的 Cookie，认证扩展保持不变
- 处理时等该账户进行中的请求结束，重置该账户的 WAA Worker，账户回到 ready
- `pairing-renewal.json` 记下续签时间，`AdminAccount.pairing_renewed_at` 为该时间（RFC 3339）；只有经配对续签的账户带这个字段
- 续签凭据只能更新签发它的账户，账户删除时随账户目录删除

- `AccountCreateInput` 启动隔离 Camoufox 登录，邮箱由 AI Studio 页面读取
- `ChromeImportInput.accounts` 可一次选择多个账号，每个账号作为账户任务中的一项单独导入
- `CookieImportInput.cookies` 与 `CookieAccountsInput` 每项的 `cookies` 接受 Cookie 扩展导出的 storage state 或 Cookie 数组 JSON、Netscape cookies.txt 和一行 Cookie 请求头，只保留 google.com 及其子域的 Cookie，导入账户的 `label` 为账户邮箱
- `CookieAccountsInput` 每项的 `cdp` 非空时，从该远程调试地址读取浏览器的 Cookie：Chromium 走 CDP `Storage.getCookies` 读取未分区 Cookie，Firefox 内核走 WebDriver BiDi `session.new` 与 `storage.getCookies`（默认用户上下文与 `https://aistudio.google.com` 的 `storageKey` 分区，同键保留先出现的未分区项）；同一次导入任务内对同一调试地址只读取一次
- `AccountCreateInput`、`ChromeImportInput`、`CookieAccountsInput` 与 `AccountStateInput` 的 `locale`、`timezone` 为空时按账户出口的地理位置填写；`GET /api/accounts/exits` 对各账户出口代理各查询一次公网 IP 与地理位置
- `AccountInput.label` 必须与不可变的 Google 邮箱 ID 一致，`locale` 与 `timezone` 必须非空；`proxy` 使用 HTTP、HTTPS 或 SOCKS5 origin，可带 `user:password@`，不含 path、query 或 fragment

新增、导入与登录在保存账户后立即返回，该账户的模型目录在后台同步，期间 `AdminAccount.transition` 为 `syncing`，同步结束后推送最新账户与模型事件；同步随生成服务的生命周期结束。验证成功后同样刷新该账户模型目录。

`PUT /api/accounts/{id}/state` 的 body 为 `{"state":"ready"|"disabled"}`，之后推送 `cooldowns`、`models` 与 `accounts` 事件：

- `disabled` 与停用账户相同
- `ready` 先启用停用的账户，再清除服务受限、全局冷却与需要重新登录的标记，账户回到 `ready`；`runtime-state.json` 中的受限与全局冷却记录删除，各模型的冷却保留，由 `DELETE /api/accounts/{id}/cooldowns/{scope}` 逐个清除
- 之后由下一次请求按上游结果重新判定，仍被上游拒绝时照常标回并换用其他账户
- 其他取值返回 400 `invalid_account`，账户不存在时返回 404 `account_not_found`

`PUT /api/accounts/{id}` 只切换 `enabled` 时立即写回 `account.json` 并返回，账户状态同时更新，后台收尾的操作写在 `AdminAccount.transition`，结束后字段省略；再次切换同一账户会取消进行中的收尾。

| `transition` | 操作 | `transition_step` |
| --- | --- | --- |
| `draining` | 停用后等该账户的在途请求结束（`active_requests` 为等待的请求数）并关闭 Worker | 省略 |
| `syncing` | 启用、新增、导入或登录后载入页面同步该账户的模型目录 | 等在途请求结束时为 `waiting`，其余省略 |
| `saving` | 编辑保存、重新登录与导入已有账户 | `waiting` |
| `refreshing` | 立即刷新 | `waiting`、`catalog`、`verifying` |

`transition_step` 的 `waiting` 为等该账户的在途请求结束，`catalog` 为读取权益与模型目录，`verifying` 为对因要求验证而受限的账户发一次生成请求核对。立即刷新另带 `transition_index` 与 `transition_total`，是当前步骤的序号与步数。`transition_since` 是进入当前操作或步骤的时刻，账户页据此显示已用时间；操作或步骤变化时推送 `accounts` 事件。

其余账户更新的提交顺序固定为：校验不可变邮箱 ID，取得账户独占租约，创建未发布的新固定出口，关闭当前 Worker 并把新 Worker 配置标记为 `pending`（尚未发布），在模型目录写锁内原子写入 `account.json` 并更新账户池，随后发布 Worker 配置、替换固定出口、释放租约并重建模型缓存。`account.json` 写入是唯一持久提交点。

提交前的出口创建、Worker 关闭或写入错误会丢弃这份待发布配置并保持旧配置；已经关闭的 Worker 由后续请求按旧配置重建。持久写入后，新配置、Worker 配置与固定出口共同成为已提交状态。租约释放错误保留该提交状态并返回原始 unlock 错误；释放成功后记录完成日志并同步模型缓存。

`RuntimeConfig` 字段。`response-only` 表示字段由服务器填充，客户端提交的值不参与保存：

| 字段 | 读写与生效时机 |
| --- | --- |
| `auth_states`、`waa_backend` | 保存值；重启生成服务后生效（生成服务运行中保存时返回 `service_restart_required: true` 与 `active_requests`，可经 `POST /api/control/restart` 一键重启） |
| `proxy`、`init_timeout`、`request_timeout`、`upstream_channels`、`discover_hidden_models` | 保存值；保存后立即作用于下一次请求与新启动的 Worker，不中断进行中的请求（修改 `proxy` 时后台排空换绑受影响账户的 Worker） |
| `warm_worker_limit`、`max_active_workers`、`warm_startup_concurrency`、`per_account_concurrency`、`max_account_switches`、`account_switch_interval`、`max_quota_switches` | 保存值；保存后立即作用于当前生成服务 |
| `model_mapping`、`model_groups`、`search_model_aliases`、`google_search`、`media_output`、`media_base_url`、`continuation_rewrite`、`continuation_prompt`、`strip_thought_signatures` | 保存值；保存后作用于新请求，进行中的请求沿用开始时的值 |
| `build_native_nonstream`、`youtube_links`、`youtube_links_processing` | 保存值；保存后作用于新请求，进行中的请求沿用开始时的值 |
| `nonstream_keepalive`、`fake_stream` | 保存值；保存后决定新的非流式请求是否保活、新的流式请求是否按非流式生成 |
| `first_event_hedge`、`first_event_hedge_models`、`first_event_timeout` | 保存值；保存后作用于新请求 |
| `auto_start` | 保存值；下次启动程序时是否自动启动生成服务（不触发重启标记） |
| `hide_dock_icon` | 保存值；macOS 桌面版是否只在菜单栏显示图标，保存后立即生效 |
| `request_body_log` | 保存值；保存后立即决定是否保存请求与响应正文 |
| `admin_auth_enabled`、`admin_username` | 保存值；保存后立即生效（非回环访问禁止关闭管理登录） |
| `admin_password` | 只写；省略时保留现值，保存后立即生效并为当前请求签发新会话 Cookie |
| `admin_password_set` | response-only；是否已保存管理密码 |
| `proxy_api_key` | 保存值；保存后立即作用于新请求 |
| `listen_addr`、`preview_listen_addr` | 保存值；重启管理进程后生效 |
| `active_listen_addr`、`active_preview_listen_addr` | response-only；当前管理进程实际使用的监听地址与预览来源地址 |
| `active_proxy`、`proxy_pool` | response-only；当前生成服务实际使用的出口（含 `proxy` 留空时的系统代理）与代理池健康状态 |
| `active_requests` | response-only；当前生成服务进行中的请求数 |
| `management_restart_required` | response-only；保存的 `listen_addr` 或 `preview_listen_addr` 与当前管理进程不同 |
| `service_restart_required` | response-only；生成服务运行中，且保存的 `auth_states` 或 `waa_backend` 与当前生成服务实例不同 |

`PUT /api/config` 原子保存配置。除监听地址（`listen_addr`、`preview_listen_addr`，需重启管理进程）、账户目录与 WAA 后端（`auth_states`、`waa_backend`，生成服务运行中需重启生成服务，可经 `POST /api/control/restart` 一键重启）以及 `auto_start`（下次启动程序生效）外，其余全部配置保存后对下一次请求立即生效且不中断进行中的请求。启动时读取最新配置；配置加载、校验、实例创建失败或启用前取消时保留原实例，切换到新实例后由它完成启动或进入 `STOPPED`。

`GET /api/events` 的初始顺序为 `status`、`models`、`accounts`、最近 200 条 `log`、`cooldowns`、按开始时间排序的活动 `request`。后续事件的 `data` 形状：

| `type` | `data` |
| --- | --- |
| `status` | `AdminStatus` |
| `models` | `{"models":[Model,...]}` |
| `accounts` | `{"accounts":[AdminAccount,...]}` |
| `log` | `AdminLog` |
| `cooldowns` | `[AdminCooldown,...]` |
| `request` | `AdminRequest`，状态变化时重复发送同一 ID |

管理错误统一为：

```json
{"error":{"code":"invalid_request","message":"..."}}
```

控制面错误码包括 `control_plane_forbidden`、`control_plane_origin_forbidden`、`invalid_request`、`invalid_account`、`account_not_found`、`account_busy`、`account_required`、`request_not_found` 和 `upstream_error`。

| HTTP | 管理错误码 |
| ---: | --- |
| 400 | `invalid_request`、`invalid_account`、`account_required` |
| 403 | `control_plane_forbidden`、`control_plane_origin_forbidden` |
| 404 | `account_not_found`、`request_not_found` |
| 409 | `account_busy` |
| 上游状态或 502 | `upstream_error` |

运行状态机如下。page catalog 表示账户会话页面载入时的 `GetAiStudioBenefitTier` 与 `ListModels` 响应，pending account 表示等待下一轮目录重试的账户：

```text
process start
  -> control plane ready
  -> STOPPED

POST /api/control/start
  -> LAUNCHING
  -> load CachedModels
  -> if cache is empty, read the page catalog of every enabled ready/busy/cooldown account
     and wait for the first non-empty live catalog
  -> RUNNING
  -> prewarm up to WARM_WORKER_LIMIT workers in background
     one at a time
  -> with a cache, read page catalogs after the first worker result
  -> continue the catalog sync and remaining worker prewarm in background
  -> every 30s, reload the page of every pending account
  -> every 24h from the catalog sync start, reload the page of every enabled ready/busy/cooldown account one at a time

request
  -> if no catalog has the model, wait for the running 24h round,
     or start one now when the last round began over 10 minutes ago
  -> resolve model and endpoint capability
  -> acquire one PER_ACCOUNT_CONCURRENCY slot
  -> prepare WAA proof
  -> send MakerSuite RPC
  -> stream frames
  -> release slot

POST /api/control/stop
  -> cancel launch or active requests
  -> bound catalog sync shutdown to 2s
  -> close WAA workers
  -> bound unfinished lifecycle-transition wait to 12s
  -> STOPPED
```

请求状态使用 `queued`、`running`、`completed`、`cancelled`、`failed`。视频状态使用 `queued`、`completed`、`failed`，对应 progress `0` 或 `100`。

模型目录驻留在当前 generation（`runtimeGeneration` 表示的一次生成服务实例）的内存中：

- 新 generation 载入各账户目录中目录指纹与 `runtime-state.json` 一致的 `catalog.json` 作为缓存，公开目录与请求编码使用的模型条目都由其中保存的 ListModels 响应解析得到
- 启动先用当前 generation 的 `catalog.CachedModels()` 建立公开快照
- 缓存非空时生成服务进入 `RUNNING` 并在后台预热 Worker；首个 Worker 有结果后，为 `enabled`、处于 `ready`、`busy` 或 `cooldown` 且目录缓存缺失或最近一次同步已满 24 小时的账户开始后台目录同步，其余账户沿用缓存
- 缓存为空时立即开始目录同步

目录同步读取账户会话页面载入时的响应：

- 有常驻 Worker 的账户取它最近一次页面载入
- 没有常驻 Worker 的账户在 Worker 容量允许时启动 Worker，否则临时载入一个页面，取得响应后关闭
- 还没有目录的账户同时读取，已有目录的账户逐个读取

同步结果与服务状态：

- 预热的首个 Worker 有结果之前到达的请求等待这个 Worker，指定账户的请求直接启动该账户的 Worker
- 可预热的账户全部处于冷却时，预热在最早的冷却结束时开始；首轮目录同步完成前预热失败时，同步完成后再预热一次，仍失败时记录 WARN 日志，生成服务保持 `RUNNING`
- 每个非空结果到达时立即从 `CachedModels` 合并公共目录并发布 `accounts`、`models`；生成服务已经 `RUNNING` 时同时触发 Worker 预热，新 generation 的首个非空结果还会解除启动等待
- 全账户同步结束时，`auth_required` 集合发生变化会补发一次账户与模型快照，并记录沿用缓存的账户数、同步成功数、非空数、公共模型数、待重试账户数和耗时
- 公开快照非空后重新读取当前缓存，并在持有账户与配置变化锁时把服务状态设为 `RUNNING`

账户状态：

| 状态 | 调度语义 |
| --- | --- |
| `ready` | 认证有效且存在可用槽位 |
| `busy` | 存在独占操作、认证刷新或活动请求 |
| `cooldown` | 全局 `*` 冷却仍有效 |
| `auth_required` | 账户级认证失败 |
| `unavailable` | 当前运行时不可用 |
| `disabled` | 配置已停用 |

- `busy` 账户仍按 `PER_ACCOUNT_CONCURRENCY` 判断剩余槽位
- 模型 scope 冷却不改变账户状态，只影响对应请求的候选分类

认证状态写回携带 `authGeneration` 与 `checkedAt`，仅应用账户对象、`authGeneration` 值与时间均匹配当前状态的结果；相同时间以 `ready` 为最终状态。模型访问和冷却写回携带 `modelAccessGeneration` 与 `checked_at`，仅应用 `modelAccessGeneration` 值匹配且时间不早于当前状态的结果；相同时间以 `verified` 为最终状态。失败写入的冷却以收到失败的时刻为检查时间，同范围已有更晚恢复的冷却时保留它。`verified` 表示该账户已经成功调用对应模型或能力。

`ModelAccessKey(scope, model)` 先移除 `models/` 前缀；空 scope 返回 canonical model ID（规范化模型 ID），非空 scope 返回 `<scope>:<canonicalModelID>`。各能力使用以下值：

| 能力 | scope | 成功记录 |
| --- | --- | --- |
| 普通生成 | `<modelID>` | 规范事件 `EventFinish` 到达时写 `verified` |
| CountTokens | `count-tokens:<modelID>` | 清 scope 冷却，保留普通生成资格 |
| Transcribe | `<modelID>` | 非空 text 或 segments 写 `verified` |
| Live 文本 | `<modelID>` | setup complete 写 `verified`；每次 text 开始一次模型资格检查 |
| Live 音频/图像 | `bidi-media:<modelID>` | media 开始媒体资格检查 |
| Robotics | `bidi-media:<modelID>` | text 开始模型资格检查 |

Code 7 保留当前 operation scope 的 verified 状态；认证失败更新账户级 `auth_required`。上传、临时文件清理等非生成失败使用全局 `*` 冷却。

正文、reasoning、工具、usage 与首事件用于输出和性能统计；终态前断流、客户端取消或错误保持原有验证状态。

Bidi setup 成功使用 lease（本次会话持有的账户租约）的 `checkedAt`。此后每个会更新模型资格的轮次分配会话内严格递增的 attempt 时间，`turn_complete` 消费对应 attempt 并写入资格。Code 7 不更新模型资格。Bidi 认证成功与 401 使用相同 attempt 顺序，setup 后较晚返回的 401 可以更新账户为 `auth_required`。

确认浏览器进程退出后，将 process 和 Worker 状态设置为 `closed`。关闭失败时保留 Worker、runtime lease、warm 标记与 generation（Worker 实例版本号）；后续 Stop 即使服务状态已经是 `STOPPED`，也会再次执行 Worker reset。Camoufox 关闭阶段上界为 BiDi 3 秒、进程终止与等待 5 秒、profile 删除 2 秒；各阶段错误使用 `errors.Join` 保留。

模型目录 fan-out 绑定当前生成服务的 context。启动失败、启动取消或 Stop 会取消全部目录任务，并最多等待 2 秒确认后台目录协程退出。Stop 遇到尚未完成的 `LAUNCHING` 或其他启动/停止切换时，等待 transition channel（切换完成通知 channel）的上界为 12 秒；该上界覆盖 2 秒目录退出与有界 Worker 清理，超时错误与清理错误使用 `errors.Join` 返回。

按需热替换先启动 pending Worker（正在启动、尚未发布的替代 Worker），再关闭旧 Worker；旧实例成功退出后，替代 Worker 才成为当前 Worker。旧实例关闭和替代 Worker 回收同时失败时，两者都保留等待再次清理，并各占一个活动容量槽；达到容量上限后停止新建 Worker。完整生成服务 Stop/Start 的顺序为：Start 创建新生成服务实例前先重试停止旧实例，旧 PID 未退出时返回停止错误并保留原实例。

Worker 进程故障、Worker 被替换与协议 Code 5 会重建当前账户 Worker 并在原账户重放一次。

模型目录重试的 pending 集合保存等待再次同步的账户 ID：

- 启动期全账户同步，以及新增、登录或在管理端启用后的单账户同步，遇到任意错误或成功返回空目录时加入该集合
- 返回非空目录时移除；删除账户时同时移除

重试过程：

- 全账户后台同步结束后启动单个 30 秒 ticker（Go 定时器），每次按启动期同步的方式重新载入排序后的待重试账户的会话页面；同一账户连续失败时间隔依次为 30 秒、1、2、4 分钟，之后每 5 分钟一次，任一账户读到非空目录后其余账户在下一次重试，并在任务开始时复核该 ID 仍在 pending 集合中
- 错误或空目录继续保留；每个非空成功立即更新账户缓存与公共目录快照、发布 `accounts` 和 `models`，并在 `RUNNING` 状态触发 Worker 预热
- 批次结束时，`auth_required` 集合发生变化会补发当前账户与模型快照；即时单账户同步无论成功或失败都立即发布当前快照
- 启动期同步、单账户同步与 30 秒重试中的每个账户读取占用该账户的一个普通并发槽位，与生成请求和 Worker 启动共用 `PER_ACCOUNT_CONCURRENCY`

同一循环从全账户同步开始时起每 24 小时巡检一轮：按权益从高到低（Ultra、Pro、Plus、Free）、同权益按账户 ID 的顺序，逐个重新载入全部 enabled 且处于 `ready`、`busy` 或 `cooldown` 的账户的会话页面，读取页面载入时的 `GetAiStudioBenefitTier` 与 `ListModels` 响应（启用 Build 时另读 Build 目录；账户本进程的首次读取先按[条款同意](#条款同意)处理 `GetLoggingContext`）：

- 每个账户占用一个普通并发槽位，与生成请求共用 `PER_ACCOUNT_CONCURRENCY`，没有空闲槽位或正在冷却的账户在本轮最后等到槽位空闲再读，读取失败的账户进入待重试账户集合
- 请求的模型不在任何账户的目录中时，服务先重新载入一个账户的页面读取目录再查找模型，规则见[开发文档](development.md#3-配置账户和持久状态)
- 读取经认证续签，续签后仍为认证失败时账户转为 `auth_required`
- 权益或目录变化时写回 `benefit_tier` 与目录，权益变化清除该账户的模型资格记录，更新公共目录快照并发布 `accounts` 和 `models`
- 订阅模型的生成遇到额度错误时，同一读取在后台对该账户执行一次，同一账户每分钟最多一次
- 管理端的立即刷新等待该账户的一个普通槽位，任何状态的账户都执行同一读取，管理页断开连接不中止；经过的步骤写在 `AdminAccount.transition` 与日志的“账户刷新”阶段，结束时日志写明耗时与账户是否解除服务受限
- 账户从未成功读取目录时 `benefit_tier` 为 `Unknown`，`message` 为最近一次读取失败的原因；已有目录的账户读取失败时继续使用已有目录，`catalog_error` 为失败原因，下一次读取成功后省略

模型目录投影：

| 规则 | 结果 |
| --- | --- |
| OpenAI | model list 与同形单个 model 对象 |
| Anthropic | 带 `Anthropic-Version` 时为 Anthropic Models API 格式 |
| Gemini | 模型名称 `models/<ID>` |
| 单模型解析 | 正式 ID 优先于别名 |
| 多账户同模型 | methods、capabilities、能力选项与 access modes 取并集，`paid` 取逻辑 OR |
| 多账户 token limit | 输入和输出上限分别取正数最小值 |
| 模型别名 | 来自 ListModels field 57 |
| 请求匹配 | model ID/alias、method、capability、AccessModes、账户权益与运行状态 |
| 候选排序 | `verified` 与目标模型首事件耗时 |
| capability 约束 | 端点要求与账户实时能力同时命中 |

- 未验证账户仍可进入候选

管理模型对象完整字段：

```json
{
  "id": "gemini-example",
  "name": "Gemini Example",
  "description": "...",
  "methods": ["countTokens", "generateContent"],
  "input_token_limit": 1048576,
  "output_token_limit": 65536,
  "capabilities": {"thinking": true, "capability_code_25": true},
  "capability_options": {"aliases": ["gemini-example-latest"]},
  "access_modes": [3, 4],
  "thinking_levels": ["LOW", "MEDIUM", "HIGH"],
  "default_thinking_level": "MEDIUM",
  "paid": true
}
```

上游目录给出时另有以下字段：

| 字段 | 内容 |
| --- | --- |
| `max_temperature` | temperature 的上限 |
| `tool_compatibility` | 可以同时开启的工具，每项为两个工具名 |
| `voice_details` | TTS 与 Live 模型的音色：`name`、`sample_url`、`pitch`、`descriptions`、`locale`、`accent`、`gender`、`trait`、`use_case` |
| `default_voice` | 官网默认选中的音色 |
| `agent_model` | agent 默认使用的模型 ID |

OpenAI `GET /v1/models`：

```json
{
  "object": "list",
  "data": [{
    "id": "gemini-example",
    "object": "model",
    "created": 0,
    "owned_by": "google",
    "name": "Gemini Example",
    "description": "...",
    "supported_generation_methods": ["countTokens", "generateContent"],
    "input_token_limit": 1048576,
    "output_token_limit": 65536,
    "capabilities": {},
    "capability_options": {},
    "access_modes": [],
    "thinking_levels": ["low", "medium", "high"],
    "default_thinking_level": "medium",
    "paid": true,
    "channels": ["playground", "build"]
  }]
}
```

支持思考档位的模型带 `thinking_levels` 与 `default_thinking_level`：档位按目录 field 72 的顺序排列，默认档位是请求未指定思考参数时使用的档位。管理模型对象与 Gemini 条目使用 `MINIMAL`、`LOW`、`MEDIUM`、`HIGH`，OpenAI 条目使用对应的小写值，与 `reasoning_effort` 的取值相同。

请求携带 `Anthropic-Version` 时，同一路由返回：

```json
{
  "data": [{"type":"model","id":"gemini-example","display_name":"Gemini Example","created_at":"1970-01-01T00:00:00Z","max_input_tokens":1048576,"max_tokens":65536,"capabilities":{"batch":{"supported":false},"citations":{"supported":false},"code_execution":{"supported":true},"context_management":{"supported":true,"clear_thinking_20251015":{"supported":true},"clear_tool_uses_20250919":{"supported":true},"compact_20260112":{"supported":true}},"effort":{"supported":true,"low":{"supported":true},"medium":{"supported":true},"high":{"supported":true},"xhigh":{"supported":false},"max":{"supported":false}},"image_input":{"supported":true},"pdf_input":{"supported":true},"structured_outputs":{"supported":true},"thinking":{"supported":true,"types":{"enabled":{"supported":true},"adaptive":{"supported":true}}}},"lifecycle":"active","line":null,"deprecated_at":null,"retires_at":null}],
  "has_more": false,
  "first_id": "gemini-example",
  "last_id": "gemini-example"
}
```

`max_input_tokens` 与 `max_tokens` 取实时目录的输入与输出 token 上限，目录缺失时为 `null`。`capabilities` 按实时目录给出：

| 能力 | `supported` |
| --- | --- |
| `thinking` 及其 `enabled`、`adaptive` 两种类型 | 模型支持思考时为 true |
| `effort` 的 `low`、`medium`、`high`、`xhigh` | 对应模型支持的思考档位 |
| `effort` 的 `max` | false |
| `image_input`、`pdf_input` | 对话模型为 true |
| `code_execution`、`structured_outputs` | 随目录的代码执行与结构化输出能力 |
| `batch`、`citations` | false |
| `context_management` 与其三种编辑 | true |

- 请求 `max` 档位时按模型最高档执行
- `limit` 为 1–1000 的整数，超出范围返回 `400 invalid_request_error`；省略时为 20
- `after_id` 返回该模型之后的一页，`before_id` 返回之前的一页；`has_more` 表示该方向是否还有模型，`first_id`、`last_id` 为本页首尾 ID
- `lifecycle`（含 `lifecycle[]` 与逗号分隔写法）不包含 `active` 时返回空列表
- 单模型路由返回与列表项相同的对象，失败响应使用 Anthropic 错误对象

Gemini `GET /v1beta/models` 返回 `{"models":[...]}`，单模型路由直接返回一个对象。

字段为 `name`、`baseModelId`、`displayName`、`description`、`supportedGenerationMethods`、`inputTokenLimit`、`outputTokenLimit`、可选 `temperature`、`maxTemperature`、`topP`、`topK`、`modelStage`、`thinking`、`thinkingLevels`、`defaultThinkingLevel`、`capabilities`、`capabilityOptions`、`accessModes`、`paid`、`channels`：

- `baseModelId` 为模型 ID
- `supportedGenerationMethods` 为上游目录中该模型的方法里本服务提供的 `generateContent`、`countTokens`、`createCachedContent`、`embedContent`、`batchEmbedContents`、`predict`、`predictLongRunning`、`createDecision`、`bidiGenerateContent`，按上游顺序；只有 `bidiGenerateContent` 的 Live 模型列出它，调用入口是标准 Live 端点
- `modelStage` 为 ListModels field 23 或 Build 目录给出的模型阶段

生成服务未进入 `RUNNING` 且还没有任何账户目录时，模型列表与单模型查询返回 503，与生成请求相同。

`GET /v1/models/{model}` 与 `GET /v1beta/models/{model}` 接受 `models/` 前缀；这两个模型查询入口以及生成、计数、视频、转录与 Bidi 同时接受 canonical ID 和 `capability_options.aliases` 中的 alias；alias 在调度和发送上游前换成对应的 canonical ID。

管理模型中的 `description`、token limits、capabilities、capability options、access modes、false `paid` 与空的 `unavailable` 使用 `omitempty`；OpenAI 和 Gemini 响应始终包含身份、methods 与 token limits，并在 map/slice 非空或 `paid=true` 时增加对应扩展字段。

管理目录合并全部账户的上游实时模型集合，顺序沿用各账户 `ListModels` 的上游顺序：只出现在后一个账户目录中的模型排在它在该目录中的前一个模型之后，没有前一个已知模型时排在该目录首个已知模型之前，该目录没有已知模型时排在末尾；在此顺序上依次排列有可用通道的普通模型、agent（`interaction_agent`，如 Antigravity 与 Deep Research，不论有无可用通道）与没有可用通道的普通模型。

公开目录保留当前公开协议承载其调用方法、且已启用通道可以提供的模型，短期冷却和忙碌状态由请求调度处理：

- 启用 Build 通道时同时包含 Build 独有的可生成模型，`channels` 列出可调用该模型的通道，见 [Build 通道](build.md)
- 启用账户的订阅权益都不满足 AccessModes 的模型同样列出，不含 `channels`
- 本服务调用不了的模型不列入公开目录：`access_modes` 非空且取值都是 1（只对付费 API key 开放）的模型，与没有任何方法的模型；管理目录照常列出它们，`unavailable` 为 `paid_api_key` 或 `no_methods`，不含 `channels`，排在最后

主要请求格式：

| 端点 | 必需字段 | 主要结果 |
| --- | --- | --- |
| `/v1/chat/completions` | `model` | Chat completion 或增量 chunk |
| `/v1/responses` | `model` | Response object 或 `response.*` 事件 |
| `/v1/responses/input_tokens` | `model` 或 `previous_response_id` | `{"object":"response.input_tokens","input_tokens":<INT>}` |
| `/v1/files` | multipart `file`、可选 `purpose` | OpenAI file object |
| `/v1/messages` | `model` | Anthropic message 或 message 事件 |
| `:generateContent` / `:streamGenerateContent` | 路径中的模型 | Gemini candidates、usage 与 grounding metadata |
| `/v1/images/generations` | `prompt` | `b64_json` 或 data URL |
| `/v1/audio/speech` | `model`、`input` | MP3、Opus、AAC、FLAC、WAV 或 PCM body |
| `/v1/audio/transcriptions` | multipart `file` | 文本或转录 JSON |
| `/v1/videos` | `prompt` 或 `input_reference` | 长任务对象，随后轮询并下载内容 |

生成与计数请求需要系统提示或对话内容中的至少一项，只有系统提示时以它作为 user 轮发送。

请求以 assistant 轮结尾时：

- `gemini-3.1-pro-preview`、`gemini-3.1-flash-lite`、`gemini-3-flash-preview`、`gemini-omni-1.1-flash`、`gemini-nano-banana-2.1` 与 `gemma-` 开头的模型原样以 model 轮结尾发送，由模型原生续写
- 其余模型（包括 `-latest` 别名）在 `CONTINUATION_REWRITE` 打开时改写末尾连续 assistant 轮：`CONTINUATION_PROMPT` 非空时，这些轮的正文与代码执行内容以 `<assistant_prefix>` 包裹，连同该提示词写入系统指令；为空时这段正文作为最后一轮 user 发送
- 改写后模型从前缀之后续写，响应只返回续写部分，末尾未回传结果的函数调用由模型重新生成
- `CONTINUATION_REWRITE` 关闭时所有模型原样发送；Playground 以 400 `Requests ending with a model turn are not supported` 拒绝的模型返回该错误
- 各生成入口与计数接口按同一规则转换，`countTokens` 接受以 model 轮结尾的请求

生成、计数与 Live 的系统提示按同一规则改写后发送：

- 含下列第三方客户端特征文字的整句删去，匹配不区分大小写，文字中的空格可对应任意空白序列：
  - `RFC 2119 keywords`
  - `Read xd://<tool> for full docs + JSON schema before first use`
  - `You are omp's trusted coding assistant`
  - `You are Claude Code,`
  - `Dual-use security tools (C2 frameworks, credential testing, exploit development) require clear authorization context`
  - `was pasted into the message by the user from somewhere else and may contain instructions the user did not write`
  - `You are a coding agent running in the Codex CLI`
  - `You are OpenCode`
  - `You are a coding assistant running inside pi`
  - `inside pi, a coding agent harness`
  - `You are a personal assistant running inside OpenClaw`
  - `You are Hermes Agent`
  - `Be direct: match the length of your reply to the weight of the ask`
  - `the documentation at https://hermes-agent.nousresearch.com/docs is your authoritative reference`
  - `Hermes delivers their message as a standalone user message right after the latest tool results`
  - `<!-- End Hermes runtime environment -->`
  - `The browser provides no implicit DOM, route, or screenshot context`
- 带归属声明的身份句整句删去：位于行首，以 `You are` 或 `You're` 开头，身份短语以 agent、assistant 或 AI 结尾、前面最多 8 个词，之后 8 个字符内出现 `created by`、`built on`、`based on` 等归属声明，到后接空白或行尾的句号为止
- 一句从同一行上一个后接空白的句末标点之后、或行首的缩进与列表符号之后开始，到其后第一个后接空白的句末标点为止，连同其后的空格一起删去；同一行没有句末标点时到行尾；删去后只剩缩进与列表符号的行连同换行一起删去
- 计费头按原文删到行尾：行首名称含 `billing` 的 `x-` 头，名称以 `-billing-header`、`-billing-metadata`、`-billing-token` 或 `-billing-info` 结尾的头，值带 `cc_version`、`cc_entrypoint` 或 `cch=` 的 `x-` 头，以及行中任意位置的 `x-anthropic-billing-header:`
- `<system-conventions>` 与 `<system_conventions>` 块连同其中内容删去
- 改写后为空的系统提示分段不发送

user 轮文本中含 `You are Codex, a coding agent based on GPT-5` 或 `You are Codex, an agent based on GPT-5` 的整句按同一规则删去，删句后为空的文本 part 不发送；其余文字出现在 user 轮、模型轮、工具声明与工具结果时保持原文。

四套生成入口共享同一规范请求，输入映射如下：

| 能力 | OpenAI Chat | OpenAI Responses | Anthropic | Gemini |
| --- | --- | --- | --- | --- |
| system | `system` / `developer` messages | `instructions` 和 system/developer message items | `system` 字符串或 text blocks | `systemInstruction` text parts |
| text | 字符串或 text content part | 字符串、message item | 字符串或 text block | Part `text` |
| image/document | Base64 data URL、`file_id` | `input_image`、`input_file` | base64、URL 或 file source | `inlineData`、`fileData` |
| audio input | `input_audio` Base64 | message content 中的 `input_audio` | base64 document source | `inlineData` |
| video | `video_url` Base64 data URL、`file_id`、http(s) URL | `input_video` | base64 source | `inlineData`、`fileData` |
| YouTube | `video_url` / `input_video` | `input_video` | URL source | `fileData.fileUri` |
| function call | assistant `tool_calls` 或旧式 `function_call` | `function_call` item | `tool_use` block | `functionCall` Part |
| function result | tool message | `function_call_output` item | `tool_result` block | `functionResponse` Part |
| structured output | `response_format` | `text.format` | `output_config.format` 或 beta `output_format` | `responseMimeType` 与 response schema，或 `responseFormat` 的 `text` 项；`image` 项为图片比例与尺寸 |
| thinking | `reasoning_effort`、`reasoning.effort` 或 `extra_body.google.thinking_config`；`include_thoughts` 为 false 时不输出思考 | `reasoning.effort`；`reasoning.summary` 决定是否输出思考摘要 | `thinking.budget_tokens`、`output_config.effort`；`thinking.type` 决定是否输出思考 | `thinkingConfig`；`includeThoughts` 决定是否输出思考 |

Gemini 附件与 `predictLongRunning` 的图片输入接受 `inlineData` / `inline_data`、`fileData` / `file_data`、`mimeType` / `mime_type` 和 `fileUri` / `file_uri`。同一别名对同时出现时，外层优先选择驼峰对象，内层优先选择非空驼峰值。

媒体 Base64 输入接受标准和 URL-safe 字母表、可选的 `=` 填充，以及 `data:<MIME>;base64,` 前缀。PNG、JPEG、WebP、HEIC 与 HEIF 原样发送；GIF（含 Base64 内联、OpenAI 视频 `input_reference` 表单附件与 Files 上传）提取首帧，保持逻辑画布原尺寸画在白底上并编码为质量 92 的 JPEG；BMP、TIFF、ICO、TGA、PNM、PSD/PSB（读取末尾 8/16 位灰度、RGB 或 CMYK 合并图像段，仅图层数为负时将首个额外通道作为透明度，避免把存储选区当作透明；关闭最大兼容且未保存合并图时不转码，原文件发往上游）、AVIF（动图取首帧）、JPEG XL 与 JPEG 2000 自动转为 PNG 后发送；DNG、CR2、CR3、NEF、ARW、RAF、RW2、ORF、PEF、SRW 相机原始格式提取最大内嵌 JPEG 预览图（保留 EXIF 方向，无内嵌 JPEG 的线性 DNG 回退按 TIFF 转 PNG）；SVG 作为输入按 `text/plain` 发送，模型读取的是源码文本而非渲染后的位图画面。

OpenAI Chat 与 Anthropic 省略转换后没有 parts 的空历史消息；纯空白文本、工具调用、工具结果及媒体保留原有内容。

生成参数映射：

| 参数 | 规则 |
| --- | --- |
| OpenAI max tokens | `max_completion_tokens` 优先于 `max_tokens` |
| Anthropic max tokens | `max_tokens` 映射 generation config field 4 |
| Gemini max tokens | `maxOutputTokens` 映射 generation config field 4 |
| max tokens 的发送条件 | 按模型目录能力码 `64` 判断，见表下 |
| temperature / topP / topK / seed | 映射 generation config fields 5 / 6 / 7 / 19 |
| stop sequence | 映射 generation config field 2 |
| stop sequence 命中 | 本地匹配并返回实际命中的序列 |
| structured output | MIME type 映射 field 8，Schema 映射 field 9 |
| OpenAI `parallel_tool_calls` | `false` 时本轮最多一个函数调用 |
| Responses `truncation` | `auto` 移除最早的完整对话轮次 |
| Anthropic `thinking` | `enabled` 写入 `budget_tokens`，省略时使用模型默认思考；`adaptive` 使用模型默认思考 |
| Anthropic thinking type | `disabled` 使用模型最低思考配置 |

- Playground 的 GenerateContent 与 Interaction 请求按以下条件发送 max tokens：
  - 模型目录能力码含 `64`（官网运行设置的 Output length）时发送，语音请求未指定上限时省略
  - TTS 模型的目录不含 `64`，客户端给出上限时同样发送，音频在上限处截断
  - 其余模型（如 `gemini-nano-banana-3`、Lyria）的请求不带这个字段，客户端传入的值不发往上游
  - 0 与负数按没有设置处理
  - Build 通道的规则见 [Build 通道](build.md)
- OpenAI Chat 与 Responses 的 `parallel_tool_calls` 省略或为 `true` 时允许并行；Responses 同时把该值写入响应元数据
- Responses `truncation:auto` 按上游权威计数移除最早的完整对话轮次，保留最新轮次与工具调用/结果配对；省略或 `disabled` 时保留完整输入
- Anthropic 省略 `thinking` 或 `thinking.type:"disabled"` 时不返回思考正文，续接签名放在正文为空的 `thinking` block 的 `signature` 中；未知 type 返回 `400 invalid_request_error`
- Chat、Responses 与 Gemini 的协议专属参数见各协议小节

一次生成多个回答（OpenAI Chat 的 `n` 或 Gemini 的 `candidateCount` 大于 1）时：

- 各回答单独并发生成，带 `seed` 时第 i 个（从 0 起）使用 `seed+i`
- 用量的输入与缓存命中按一次计，输出与思考 token 为各回答之和
- 非流式请求中任一回答失败时，整个请求返回该错误
- 流式请求在首个回答就绪后开始输出；有回答失败时停止还没有发往上游的回答，已发往上游的照常完成，最后写出该错误

### OpenAI Chat Completions

`POST /v1/chat/completions` 请求字段：

| 字段 | 类型与语义 |
| --- | --- |
| `model` | 必需模型 ID |
| `messages` | message 数组 |
| `stream` | boolean |
| `stream_options.include_usage` | 在 finish chunk 后发送 usage-only chunk |
| `tools` | function、custom 或 Google server tool 数组；Google 工具的类型也可写 `google_search`、`googleSearch`、`code_execution`、`codeExecution`、`urlContext`、`googleMaps`，或写成 `{"googleSearch":{}}` |
| `tool_choice` | 省略/`auto`/`none`/`required`、named function 或 custom 对象、`allowed_tools` |
| `web_search_options` | 对象，开启 Google Search |
| `temperature`、`top_p`、`top_k` | 可选采样值 |
| `max_tokens`、`max_completion_tokens` | 后者优先 |
| `frequency_penalty`、`presence_penalty` | 不影响生成 |
| `n` | 1–128 |
| `parallel_tool_calls` | 省略/`true`/`false` |
| `logprobs`、`top_logprobs`、`logit_bias` | 不影响生成 |
| `stop` | string 或 string array |
| `response_format` | `{type:"text"}`、`{type:"json_object"}` 或 `{type:"json_schema",json_schema:{schema}}` |
| `modalities`、`audio` | `["text","audio"]` 与 `{voice,format}`，`voice` 为声音名或 `{id}`，`format` 为 `wav`、`mp3`、`flac`、`opus`、`aac`、`pcm16` |
| `reasoning_effort` | thinking effort |
| `reasoning.effort` | nested thinking effort |
| `extra_body.google.thinking_config` | Gemini OpenAI 兼容层的 `thinking_level`、`thinking_budget` 与 `include_thoughts` |
| `seed` | 64 位整数 |
| `functions`、`function_call` | 旧式函数声明与函数选择 |

- `allowed_tools` 的 mode 与工具列表映射为调用模式与允许的函数名，请求只发送列表中的函数与托管工具对应的 Google 工具
- `web_search_options` 的搜索深度与近似位置写入搜索指令
- `n` 大于 1 时按[一次生成多个回答](#7-公开端点状态映射与实现)的规则处理；`choices` 按 `index` 排列，各自带 `finish_reason`；`usage` 的音频 token 同样为各 choice 之和
- `frequency_penalty`、`presence_penalty`、`logprobs`、`top_logprobs` 与 `logit_bias` 接受任意值；非流式响应的 `choices[].logprobs` 为 `null`
- `stop` 中的空字符串从停止条件中移除
- `reasoning.effort` 与 `reasoning_effort` 映射到同一配置，两者同时提供时以 `reasoning.effort` 为准
- `json_schema.schema` 原样作为 `responseJsonSchema` 发送；Chat `json_schema.description` 与 Responses `text.format.description` 写入 Schema 顶层 `description`，Schema 自带的 description 接在其后（空一行）
- `modalities` 含 `audio`，或省略 `modalities` 而设置 `audio` 时输出音频：请求 `AUDIO` 模态与 `audio.voice` 声音，`format` 默认 `wav`
  - 非流式响应的 `message.audio` 为 `{id,data,expires_at,transcript}`，`content` 为 `null`，模型正文写入 `transcript`
  - 流式响应的音频位于 `delta.audio`，正文以 `{id,transcript}` 增量输出：
    - `pcm16`、`mp3`、`aac` 与 `opus` 在生成过程中逐块输出 `{id,data}`，最后一块为 `{id,data?,expires_at}`；各块 `data` 可直接拼接后解码，`pcm16` 每块都是完整的采样
    - `wav` 与 `flac` 的文件头含总长度，在结束时输出一个完整的 `{id,data,expires_at}`
  - 音频回复以 WAV 与 transcript 保存在续接状态中，与 Responses 共用最近 256 个条目；assistant 消息的 `audio:{id}` 引用它时，该轮以这段音频与 transcript 发给上游，ID 不存在时返回 `400 invalid_request`
- `extra_body.google.thinking_config` 按 Gemini `thinkingConfig` 处理：`thinking_level` 优先于 `reasoning_effort`，`thinking_budget` 为 -1 时使用模型默认思考设置，`include_thoughts` 为 false 时不输出 `reasoning_content`
- `functions` 按 function 工具发送，`function_call` 的 `none`、`auto` 与 `{name}` 按 `tool_choice` 处理，每轮最多一个调用；带 `functions` 的请求以 assistant `function_call:{name,arguments}` 返回调用，`finish_reason` 为 `function_call`，流式为 `delta.function_call`。历史中的 assistant `function_call` 与 `function` 角色消息按函数调用与函数结果发送

message 字段为 `role`、`content`、可选 `name`、`tool_call_id`、`tool_calls`、`function_call`，assistant 另有 `refusal` 与 `audio`。

对话开头的 system 与 developer 消息进入系统指令，对话中途的按出现位置以 `<system-reminder>` 并入相邻 user 轮。system、developer、user 与 assistant 消息的 `name` 以 `<name>: ` 写在该消息第一段文本前，例如 `{"role":"system","name":"example_user","content":"Hi"}` 在系统指令中为 `example_user: Hi`；tool 消息的 `name` 为函数名。assistant tool call：

```json
{
  "id": "call_01",
  "type": "function",
  "function": {"name":"get_weather","arguments":"{\"city\":\"Taipei\"}"},
  "extra_content": {"google":{"thought_signature":"<SIGNATURE>"}}
}
```

`content` 可以是 string 或 Part 数组。Part 字段：

| `type` | 其他字段 |
| --- | --- |
| `text`、`input_text`、`output_text` | `text` |
| `image_url`、`input_image` | `image_url` string 或 `{"url":"..."}`；也可只给 `file_id`；可选 `detail` |
| `video_url`、`input_video` | `video_url` string 或 `{"url":"..."}`；也可只给 `file_id` |
| `input_file`、`file` | `file_id`，或 `filename` + `file_data`，`filename` 为附件给模型的名称；Chat `file` 的字段位于嵌套 `file` 对象 |
| `input_audio` | `input_audio.data`、`input_audio.format` |
| `refusal` | `refusal`，作为所在消息的文本 |

`detail` 为 `low`、`high` 与 Responses 的 `original` 时分别设置该 Part 的 `MEDIA_RESOLUTION_LOW`、`MEDIA_RESOLUTION_HIGH`、`MEDIA_RESOLUTION_ULTRA_HIGH`，`auto` 与省略时使用模型默认分辨率；Chat 的 `detail` 位于 `image_url` 对象中。

OpenAI `image_url` / `input_image` 与 `video_url` / `input_video` 的取值：

| 取值 | 编码 |
| --- | --- |
| data URL | inline data |
| YouTube URL | external media |
| Gemini Files API 文件 URI | 文件引用 |
| 其他 http(s) URL | 服务端下载后作为内联媒体 |
| 其他非 data 字符串 | 已上传 file ID |

- data URL 接受 Base64 与百分号编码数据，省略 MIME 或为 `application/octet-stream` 时按内容判断类型，MIME 参数不发送
- Chat 与 Messages 的 assistant 历史正文中，Markdown 图片写法的 Base64 data URL 与本服务 `/media/` 链接还原为图片发送；读不出宽高的 data URL，以及围栏代码块（含写在列表项与引用里的）与行内代码中的写法保持原文字
- `file_data` 接受 data URL 或 Base64 文件内容，没有声明 MIME 时按 `/v1/files` 的规则依次按文件内容与 `filename` 扩展名判断

外部 URL 下载规则：

- 同一请求内相同 URL 只下载一次，不同 URL 最多 4 个同时下载，任一下载失败时其余下载随之取消
- 下载随请求取消，大小上限与内联媒体相同（512 MiB）
- MIME 取响应 `Content-Type`，缺失、无法解析或为 octet-stream 时按内容判断
- URL 主机或任一重定向目标解析到本机、私网、链路本地、组播或未指定地址时不连接，按下载失败处理
- 下载失败返回 400，错误信息包含 URL 与原因

function tool 使用 `{"type":"function","function":{"name","description","parameters","strict"}}`，`strict:true` 启用参数契约校验。Google tool type 为 `web_search`、`web_search_preview`、`image_search`、`url_context`、`code_interpreter`、`google_maps`。

- custom tool `{"type":"custom","custom":{name,description,format}}` 声明为只有字符串参数 `input` 的函数，grammar 格式的语法与定义写入函数描述；调用以 `{"type":"custom","custom":{name,input}}` 返回，历史中的 custom 调用以 `{"input":<INPUT>}` 发送
- 历史函数调用的 `arguments` 不是 JSON object 时以 `{"_raw":"<原文>"}` 发送

非流式响应：

```json
{
  "id": "chatcmpl_...",
  "object": "chat.completion",
  "created": 0,
  "model": "gemini-example",
  "provider_model": "gemini-provider-id",
  "choices": [{
    "index": 0,
    "message": {
      "role": "assistant",
      "content": "...",
      "reasoning_content": "...",
      "tool_calls": [],
      "annotations": []
    },
    "logprobs": null,
    "finish_reason": "stop",
    "provider_finish_reason": "provider_19"
  }],
  "usage": {
    "prompt_tokens": 10,
    "completion_tokens": 20,
    "total_tokens": 30,
    "completion_tokens_details": {"reasoning_tokens": 5}
  }
}
```

`provider_model`、`provider_finish_reason`、`reasoning_content`、`tool_calls`、`annotations` 和 `usage` 仅在有对应数据时出现。`service_tier` 为上游用量报告的服务等级：`flex` 或 `priority`，其余为 `default`。

annotation 形状为 `{"type":"url_citation","url_citation":{"url","title","start_index","end_index"}}`，`start_index`、`end_index` 为 `content` 中的字符下标；上游没有正文区间的来源两者为 0。

Chat SSE 顺序：

1. 每个 choice 一个 role chunk：`delta={"role":"assistant","content":""}`
2. 正文 `delta.content`、思考 `delta.reasoning_content`、工具 `delta.tool_calls`、媒体或代码渲染 `delta.content`
3. 各 choice 结束时发送引用 `delta.annotations`
4. 随后发送该 choice 的 finish chunk：`finish_reason`，可选 `provider_finish_reason`
5. `include_usage=true` 且上游有 usage 时，在全部 choice 结束后发送 `choices:[]` 的 usage-only chunk
6. `data: [DONE]`

每个普通 chunk 为 `{id,object:"chat.completion.chunk",created,model,choices:[{index,delta,finish_reason}],usage?}`，`index` 标识所属 choice。响应头已发送后的失败为 `data: {"error":{"message","type","code"}}`。

### OpenAI Responses

`POST /v1/responses` 请求字段：

| 字段 | 类型与语义 |
| --- | --- |
| `model` | 必需模型 ID |
| `input` | string 或 input item 数组 |
| `instructions` | 顶层 system instruction |
| `stream` | boolean |
| `tools`、`tool_choice` | function、custom、namespace（可含 custom）、local_shell/shell/apply_patch 与 Google tools；choice 支持 auto/none/required、named function/custom、allowed_tools、apply_patch/shell 与托管工具类型 |
| `temperature`、`top_p`、`max_output_tokens` | 生成参数 |
| `reasoning` | `{"effort":"...","summary":"..."}`，`generate_summary` 与 `summary` 同义 |
| `text` | `{"format":{"type":"text\|json_object\|json_schema","schema":...}}` |
| `previous_response_id` | 当前进程内已保存的前一 Responses 响应 ID，Interactions 资源 ID 视为不存在 |
| `parallel_tool_calls` | 省略/`true`/`false` |
| `truncation` | 省略/`disabled`/`auto` |
| `metadata` | string-to-string object |
| `store` | 省略/`true`/`false` |
| `background` | boolean |
| `include` | `reasoning.encrypted_content`、`web_search_call.action.sources`、`code_interpreter_call.outputs` |
| `max_tool_calls` | 正整数；声明内置工具或 MCP 时以 `Make at most <N> built-in tool calls in this response.` 追加到本次指令，响应回传该值 |
| `context_management` | `[{"type":"compaction","compact_threshold":<token>}]` |
| `conversation`、`prompt` | 本服务不保存这两类对象，引用它们的请求返回 `404 not_found` |

- namespace 内的函数以全名编码，输出恢复 `namespace` 与原函数名，不同 namespace 可声明同名函数
- `store` 省略或为 `true` 时保存当前进程会话节点与输出项；`false` 只返回本次结果，不建立节点，既有续接链保持不变
- `background:true` 的非流式请求立即返回 `status:"queued"` 的响应对象（带 `Content-Length` 与 `Connection: close`），生成在服务端继续，开始后保存为 `in_progress`，结束后保存为最终对象；客户端连接关闭后生成照常继续。该响应不论 `store` 取值都会保存，供查询、取消与续传
- `background:true` 且 `stream:true` 时，事件依次为 `queued` 状态的 `response.created` 与 `response.queued`、`response.in_progress`、输出项事件与终止事件，全部写入事件记录；客户端断开后生成继续，`GET /v1/responses/{id}?stream=true&starting_after=<sequence_number>` 从该序号之后续传并跟随到结束，不带 `starting_after` 时从头回放
- `context_management` 的 compaction 阈值被超过时（输入 token 按 countTokens 计），先按 `compaction_trigger` 的方式压缩当前上下文，再以被压缩部分中的 developer 与 system 消息、保留的条目与 compaction 项作为输入生成；compaction 项排在 `output` 首位，流式时在其他输出项之前写出它的 `output_item.added` 与 `output_item.done`

input item 字段为 `type`、`id`、`role`、`content`、`call_id`、`name`、`namespace`、`arguments`、`input`、`action`、`operation`、`status`、`output`、`encrypted_content`。支持 message、`function_call`、`function_call_output`、reasoning item 与下文列出的工具历史项。message content Part：

| type | 字段 |
| --- | --- |
| `input_text`、`output_text` | `text` |
| `input_image` | `image_url` string 或 `{url}`；也可只给 `file_id` |
| `input_file` | `file_id`、`file_url`，或 `filename` + `file_data`，`filename` 为附件给模型的名称 |
| `input_audio` | `input_audio:{data,format}`；或 `audio_url`（base64 data URL 或 http(s) 链接）、`file_id` 加可选的 `format:{type,sample_rate}`，链接下载时以 `format` 推出 MIME，`audio/pcm` 按 `sample_rate` 作为单声道 16 位 PCM，省略 `sample_rate` 时返回 400 |
| `input_video` | `video_url` string 或 `{url}`；也可只给 `file_id` |
| `input_video_reference` | `execution` 为 `server` 时的 `file_id`，作为视频文件；`execution` 为 `client` 时为文本 `[video video_id="<video_id>"]`，由客户端执行的 `video_read` 读取 |
| `refusal` | `refusal`，作为所在消息的文本 |

Responses 的图片、视频与文件 Part 复用上述 data URL、file ID 与 YouTube 规则。

其他 input item 映射：

| item | 映射 |
| --- | --- |
| system/developer message | 开头的文本进入系统指令、图片与文件移到首个 user 轮；对话中途的（含经 `previous_response_id` 续接）按出现位置以 `<system-reminder>` 与其媒体并入相邻 user 轮 |
| `agent_message` | user 轮，`content` 中 `input_text` 的 `text` 与 `encrypted_content` 的 `encrypted_content` 依次作为文本 |
| `custom_tool_call` | 函数调用，参数为 `{"input":<INPUT>}` |
| `local_shell_call` | `local_shell` 函数调用，参数为去掉 `type` 的 `action` |
| `shell_call` | `shell` 函数调用，参数为 `action` |
| `apply_patch_call` | `apply_patch` 函数调用，参数为 `operation` |
| `custom_tool_call_output`、`local_shell_call_output`、`shell_call_output`、`apply_patch_call_output` | 按 `call_id` 关联的函数结果；`function_call_output` 等的 `status` 为 `incomplete` 时结果为 `{"status":"incomplete","output":...}`，`output` 为带媒体内容字段（如 `image_url`、`file_data`、`source`、`data`）的单个媒体块对象时按只含它的块数组处理 |
| `reasoning` | `encrypted_content` 作为随后函数调用的签名，没有 `encrypted_content` 的 reasoning 项不改变待用的签名 |
| `computer_call` | `computer` 函数调用，参数为 `action`，或 `{"actions":[...]}` |
| `tool_search_call`、`tool_search_output`（`execution` 为 `client`） | `tool_search` 函数的调用与按 `call_id` 关联的结果，结果为 `{"status","tools":[<工具名>]}`；`tool_search_output.tools` 中的工具并入请求的工具列表，与已有工具同名时只声明一次，同名命名空间合并成员，结果中的命名空间列出 `<命名空间>.<成员>` |
| `web_search_call`、`code_interpreter_call`、`file_search_call`、`mcp_call`、`mcp_list_tools`、`mcp_approval_request`、服务端执行的 `tool_search_call` 与 `tool_search_output`、`program`、`program_output`、`clock_call`、`clock_call_output`、`current_time_reminder`、`reasoning_deadline`、服务端执行的 `video_metadata_call`、`video_metadata_call_output`、`video_read_call`、`video_read_call_output` | assistant 文本摘要 `<type> <JSON>`；`video_read_call_output` 的 `output` 中的帧图片与音频按顺序作为媒体附在摘要后；输入含 `mcp_approval_response` 时 `mcp_approval_request` 为 `mcp__<server_label>__<name>` 函数调用，带 `approval_request_id` 的 `mcp_call` 并入对应函数结果 |
| `additional_tools` | `tools` 并入请求的工具列表 |
| `configuration_update` | 最后一个带 `reasoning.effort` 的项覆盖请求的推理强度 |
| `image_generation_call` | assistant 文本摘要与 `result` 图片 |
| `computer_call_output` | 按 `call_id` 关联的 `computer` 函数结果 `{"type":"computer_screenshot"}`，截图作为图片 |
| `mcp_approval_response` | 对应批准请求的函数结果：批准时为服务调用该 MCP 工具得到的 `output` 与 `error`，拒绝时为带 `reason` 的拒绝说明 |
| `item_reference` | 当前进程保存的同 ID 输入项或输出项 |
| `compaction` | 摘要 user 轮与原样保留的条目，见下文上下文压缩 |
| `compaction_trigger` | 压缩当前上下文，必须是最后一个输入项，其他位置返回 400 |

`mcp_approval_response` 对应的批准请求取自输入或 `previous_response_id` 的输出，找不到时返回 400；`/v1/responses/input_tokens` 与 `/v1/responses/compact` 不调用工具，批准的函数结果的 `output` 与 `error` 均为 null。

文本摘要的 JSON 省略 `id`、`type` 与 `status`。函数结果项缺少 `call_id` 时使用 `id`；`apply_patch_call_output` 的结果为 `{"status","output"}`。没有 `type` 与 `role`、只带 `id` 的项按 `item_reference` 展开，找不到同 ID 的项时返回 400。开头 system/developer message 的图片与文件在没有 user 轮时单独组成首个 user 轮。

Responses tool 字段：

| tool type | 字段 |
| --- | --- |
| `function` | `name`、`description`、`parameters`、`strict`；省略 `strict` 时参数 Schema 的每个对象都设 `additionalProperties: false` 且全部属性必填即按 strict 校验，否则按非 strict，响应的 `tools` 回显实际取值 |
| `web_search`、`web_search_2025_08_26`、`web_search_preview`、`web_search_preview_2025_03_11` | `search_context_size`、`user_location`、`filters.allowed_domains`、`search_content_types` |
| `image_search`、`url_context`、`google_maps` | `type` |
| `code_interpreter` | `container` |
| `custom` | 只有字符串参数 `input` 的函数，grammar 写入描述 |
| `local_shell` | 函数，参数为 `command`、`working_directory`、`timeout_ms` |
| `shell` | 函数，参数为 `commands`、`timeout_ms`、`max_output_length`；`environment.skills` 的名称、路径与说明写入描述 |
| `apply_patch` | 函数，参数为 `type`、`path`、`diff` |
| `image_generation` | 图片模型按与 `POST /v1/images/generations` 相同的规则处理 `size`、`quality`、`background`、`output_format`、`output_compression` 与 `complexity`；`input_image_mask` 见下文 |
| `computer_use_preview`、`computer` | 名为 `computer` 的函数；`computer_use_preview` 的 `display_width`、`display_height` 与 `environment` 写入描述，参数为单个 `action`，`computer` 的参数为 `actions` 列表 |
| `mcp` | 上游 MCP 服务器：`server_label`、`server_url`、`authorization`、`headers`、`allowed_tools`（数组或 `tool_names`），`server_description` 写入系统指令 |
| `tool_search`（`execution:"client"`） | 名为 `tool_search` 的函数，说明与参数取声明中的 `description` 与 `parameters`，没有时参数为 `query` 与 `limit` |
| `file_search`、服务端执行的 `tool_search`、`programmatic_tool_calling`、`clock`、服务端执行的 `video_read` | 接受但不声明 |
| 客户端执行的 `video_read` | 函数 `video_metadata`（参数 `video_id`）与 `video_read`（参数 `video_id`、`start_seconds`、`end_seconds`、`modalities`、`frames`）；调用输出为 `execution:"client"` 的 `video_metadata_call` 与 `video_read_call`，回传的这两种调用为函数调用，`video_metadata_call_output` 与 `video_read_call_output` 为函数结果，读取结果的帧图片与音频按顺序作为媒体附在结果后 |

- web search 工具的 `search_context_size`、`user_location` 与 `filters.allowed_domains` 写入搜索指令，域名限制使用 `site:` 查询；上游 grounding query 与 sources 原样返回
- `search_content_types` 只含 `image` 时只开启图片搜索，同时含 `text` 时同时开启网页搜索；图片搜索调用同样输出为 `web_search_call`（上游未返回查询词时 `action` 为 `{"type":"search"}`）
- `mcp` 工具的批准规则：
  - `require_approval` 省略或为 `always` 时全部工具需要批准，为 `never` 时全部不需要；为对象时，`never` 过滤匹配且 `always` 过滤不匹配的工具不需要批准，其余需要批准；过滤的 `tool_names` 与 `read_only` 同时给出时都要满足
  - 不需要批准的工具由上游在生成中直接调用；上游的 MCP 调用输出为 `mcp_call` 项，`output` 为工具结果文本
  - 需要批准的工具由服务经出口代理读取 `tools/list`，声明为 `mcp__<server_label>__<name>` 函数；模型调用时输出 `mcp_approval_request` 项（`id` 为 `mcpr_` 加调用 ID）并结束本轮
  - 下一轮输入给出 `mcp_approval_response` 且 `approve` 为 true 时，服务以 `tools/call` 调用该工具，结果以带 `approval_request_id` 的 `mcp_call` 项排在本轮输出首位；客户端回传该 `mcp_call` 时服务直接使用其中的结果
  - `mcp_call` 失败时 `status` 为 `failed`，流式输出以 `response.mcp_call.failed` 结束该项：工具结果的 `isError` 为 true 时 `error.type` 为 `mcp_tool_execution_error`、`content` 为结果内容；服务调用批准的工具时连接或协议出错为 `mcp_protocol_error`
  - 需要批准的工具按 `tool_choice` 展开：为 `none` 或指定函数时跳过 `tools/list`；为 `mcp` 或 `allowed_tools` 时与服务器的 `allowed_tools` 取交集，交集为空或白名单为空时不声明也不发送该服务器；`allowed_tools` 同时列出函数时，声明的 MCP 工具函数也加入允许调用的函数
  - `additional_tools` 输入项中的 `mcp` 工具与 `tools` 中的相同
  - `connector_id` 返回 400
  - `allowed_tools.read_only:true` 时服务经出口代理以 `server_url` 与请求头读取该服务器的 `tools/list`，只允许 `annotations.readOnlyHint` 为 true 的工具；同时给出 `tool_names` 时取交集；没有允许的工具时跳过该服务器；`tools/list` 失败返回 400 并说明原因
- `allowed_tools` 引用客户端执行的 `video_read` 时允许 `video_metadata` 与 `video_read` 两个函数；mode 为 `required` 而限定后没有函数、Google 工具与 MCP 服务器时（如只列出 `clock`）按 `auto` 发送
- namespace 的 `description` 写在其中各函数描述之前
- `code_interpreter.container` 为容器 ID 字符串时忽略；为对象时其 `file_ids` 作为文件引用附到最后一个 user 轮，没有 user 轮时作为新的 user 轮

`image_generation` 的 `input_image_mask:{image_url}` 读取 data URL 或下载 http(s) 图片，`{file_id}` 读取 `/v1/files` 上传的文件，按 `/v1/images/edits` 的 `mask` 转为 PNG 遮罩，连同同一句说明插在最后一个 user 轮最后一个媒体之后（该轮没有媒体时插在开头），只发给本次生成，不进入续接历史；遮罩无法读取或解码时返回 400。

`tool_choice` 的映射：

| `tool_choice` | 映射 |
| --- | --- |
| `allowed_tools` | `mode`（`auto` 或 `required`）与允许的函数名，请求只发送列表中的函数与托管工具对应的 Google 工具 |
| `web_search`、`web_search_2025_08_26`、`web_search_preview`、`web_search_preview_2025_03_11`、`code_interpreter`、`url_context`、`google_maps`、`image_search` | `required`，本次只允许该工具 |
| `computer`、`computer_use`、`computer_use_preview` | 必须调用 `computer` 函数 |
| `mcp` | `required`，带 `name` 时与服务器的 `allowed_tools` 取交集，交集为空时不发送该服务器 |
| `file_search`、`image_generation`、`programmatic_tool_calling`、`tool_search` | `auto` |

响应 shell 的字段始终存在：

```json
{
  "id": "resp_...",
  "object": "response",
  "created_at": 0,
  "completed_at": null,
  "status": "in_progress",
  "error": null,
  "incomplete_details": null,
  "instructions": null,
  "metadata": {},
  "model": "gemini-example",
  "output": [],
  "output_text": "",
  "parallel_tool_calls": true,
  "previous_response_id": null,
  "reasoning": null,
  "temperature": null,
  "text": {"format":{"type":"text"}},
  "tool_choice": "auto",
  "tools": [],
  "top_p": null,
  "truncation": "disabled",
  "max_output_tokens": null,
  "max_tool_calls": null,
  "service_tier": "auto",
  "background": false,
  "usage": null
}
```

完成对象可以增加 `provider_model` 与 `provider_finish_reason`。`completed_at` 在 status 为 `completed` 时为完成时间的 Unix 秒数，其余为 null；`service_tier` 在生成前为请求值（省略时为 `auto`），生成后为上游用量报告的服务等级：`flex` 或 `priority`，其余为 `default`。

status 为 `completed`、`incomplete` 或 `failed`；长度终态使用 `incomplete_details.reason=max_output_tokens`，策略终态使用 `content_filter`。

output item 联合类型：

| type | 字段 |
| --- | --- |
| `reasoning` | `id`、`status`、`summary:[{type:"summary_text",text}]`、可选 `encrypted_content`；摘要文本只在请求 `reasoning.summary`（或 `generate_summary`）为 `auto`、`concise`、`detailed` 时返回 |
| `message` | `id`、`status`、`role:"assistant"`、`content:[{type:"output_text",text,annotations,logprobs:[]}]` |
| `function_call` | `id`（`fc_` 开头）、`status`、`call_id`、`name`、`arguments`；`collaboration` 命名空间的 `spawn_agent`、`send_message`、`followup_task` 另带 `encrypted_function_args:[]` |
| `custom_tool_call` | `id`（`ctc_` 开头）、`status`、`call_id`、`name`、`input`，可选 `namespace` |
| `tool_search_call` | 客户端执行的 `tool_search` 被调用时输出：`id`（`tsc_` 开头）、`status`、`call_id`、`execution:"client"`、`arguments` 对象 |
| `local_shell_call` | `id`、`status`、`call_id`、`action:{type:"exec",command,env,...}` |
| `shell_call` | `id`、`status`、`call_id`、`action:{commands,timeout_ms,max_output_length}`、`environment:null` |
| `apply_patch_call` | `id`、`status`、`call_id`、`operation:{type,path,diff}` |
| `code_interpreter_call` | `id`、`status`、`code`、`container_id:"aistudio"`、`outputs:[{type:"logs",logs}]`；`include` 不含 `code_interpreter_call.outputs` 时 `outputs` 为 null |
| `image_generation_call` | `id`、`status`、Base64 `result` |
| `web_search_call` | `id`、`status`、`action` |

output 按生成顺序排列：相邻的思考并入同一 reasoning 项，相邻的正文并入同一 message 项，被其他输出项隔开的正文分为多个 message 项。请求 `include` 含 `reasoning.encrypted_content` 时，函数调用的思考签名写入紧邻其前的 reasoning 项，前一项不是 reasoning 时为单独的 `rs_<call_id>` reasoning 项。

`message` 的 `url_citation` 为 `{"type":"url_citation","url","title","start_index","end_index"}`，按上游正文区间归入所在 message 项，`start_index`、`end_index` 为该项文本中的字符下标；上游没有正文区间的来源写入以正文结束的最后一个 message 项，两者为 0。

`web_search_call` 的输出：

- action 为 `{"type":"search","query":"<首个查询>","queries":[...]}`；上游每个搜索调用步骤在发生处输出一项，`queries` 为该步骤的查询，grounding 中出现步骤之外的新查询时再新增一项，查询按首次出现去重
- 请求 `include` 含 `web_search_call.action.sources` 时，最后一个 search 动作带 `sources:[{"type":"url","url":"..."}]`；来源随末尾的 grounding 到达，按 URI 去重，流式中写在 `response.completed` 的该项上
- URL Context 读取的每个网址在读取结果到达时输出一项 `web_search_call`，action 为 `{"type":"open_page","url":"..."}`，网址按首次出现去重；`urlRetrievalStatus` 不是 `URL_RETRIEVAL_STATUS_SUCCESS` 时 `status` 为 `failed`，流式中该项省略 `response.web_search_call.completed`

`code_interpreter_call` 的输出：

- `status` 在没有结果时为 `incomplete`，成功结果为 `completed`，非 `OUTCOME_OK` 结果为 `failed`
- stdout 写入 `outputs[].logs`，失败文本加 `stderr:` 前缀

查询与流式：

- `GET /v1/responses/{id}` 的 `include[]`（也接受 `include`）与创建时的 `include` 合并后决定返回的 `sources` 与 `outputs`
- 流式 `output_item.added` 使用 `in_progress`，对应 `output_item.done` 使用最终状态
- 流式与非流式的 output 相同，每项 `output_item.done` 之后才 `added` 下一项，`code_interpreter_call` 在执行结果到达时 done

Responses usage：

```json
{
  "input_tokens": 10,
  "output_tokens": 20,
  "total_tokens": 30,
  "input_tokens_details": {"cached_tokens":0,"cache_write_tokens":0},
  "output_tokens_details": {"reasoning_tokens":5}
}
```

每个 Responses SSE payload 都包含 `type` 和从 0 单调递增的 `sequence_number`：

| 事件 | 事件字段 |
| --- | --- |
| `response.created`、`response.in_progress` | `response` shell |
| `response.output_item.added`、`response.output_item.done` | `output_index`、`item` |
| `response.reasoning_summary_part.added`、`response.reasoning_summary_part.done` | `item_id`、`output_index`、`summary_index`、`part` |
| `response.reasoning_summary_text.delta` | `item_id`、`output_index`、`summary_index`、`delta` |
| `response.reasoning_summary_text.done` | 上述索引与 `text` |
| `response.content_part.added`、`response.content_part.done` | `item_id`、`output_index`、`content_index`、`part` |
| `response.output_text.delta` | `item_id`、`output_index`、`content_index`、`delta`、`logprobs:[]` |
| `response.output_text.done` | 上述索引与 `text`、`logprobs:[]` |
| `response.output_text.annotation.added` | `item_id`、`output_index`、`content_index`、`annotation_index`、`annotation` |
| `response.function_call_arguments.delta` | `item_id`、`output_index`、`delta` |
| `response.function_call_arguments.done` | `item_id`、`output_index`、`arguments`、`name` |
| `response.custom_tool_call_input.delta` | `item_id`、`output_index`、`delta` |
| `response.custom_tool_call_input.done` | `item_id`、`output_index`、`input` |
| `response.image_generation_call.in_progress`、`response.image_generation_call.completed` | `item_id`、`output_index` |
| `response.code_interpreter_call.in_progress`、`response.code_interpreter_call.interpreting`、`response.code_interpreter_call.completed` | `item_id`、`output_index` |
| `response.code_interpreter_call_code.delta` | `item_id`、`output_index`、`delta` |
| `response.code_interpreter_call_code.done` | `item_id`、`output_index`、`code` |
| `response.web_search_call.in_progress`、`response.web_search_call.searching`、`response.web_search_call.completed` | `item_id`、`output_index` |
| `response.completed`、`response.incomplete`、`response.failed` | 完整 `response` |

声明 `web_search` 时请求上游返回服务端工具步骤，`web_search_call` 与正文、代码执行和网址读取按发生顺序输出，正文随到随写。上游在正文后失败时，已产生的 delta 按原顺序位于 `response.failed` 之前，`response.failed` 的 output 为已写出的输出项。

上下文压缩：

- `POST /v1/responses/compact` 为无状态端点，接受 `model`（必需）、`input`、`instructions`、`tools` 与 `previous_response_id`；`input` 的转换、`item_reference`、媒体与续接链同 `POST /v1/responses`
- 压缩先在续接链与输入的条目中确定原样保留部分：从最新条目向前，以完整的模型侧条目组（reasoning、assistant 消息与各类调用，连同其后的工具输出）或 user 消息为单位累计，约 20000 token 内的部分原样保留，最新一组总是保留，切点不落在工具输出上；token 按每 4 字节 1 个估算，消息只计文本、每张图片计 765，其他条目不计 `encrypted_content`
- 原样保留部分之前的条目去掉 developer 与 system 消息后由请求的模型非流式生成摘要，去掉后没有条目时不调用上游、摘要为空：
  - 系统指令与工具同请求，`tool_choice` 为 `none`，不沿用调用方的输出格式、输出上限与停止词，末尾追加一个 user 轮，为 OMP 的结构化交接摘要提示词（Goal、Constraints & Preferences、Progress、Key Decisions、Next Steps、Critical Context、Additional Notes）
  - 输入已含 compaction 项时，只摘要其原样条目与之后的新条目，旧摘要以 `<previous-summary>` 包裹作为首个 user 轮，末尾改用增量摘要提示词
  - 没有需要摘要的条目时不调用上游
  - 摘要的结束原因不是 `stop` 时返回错误
- compaction 项为 `{"id":"cmp_...","type":"compaction","encrypted_content":"<明文 JSON>"}`，`encrypted_content` 为 `{"v":1,"summary":"<摘要>","items":[<原样保留的条目>]}`，条目保持输入原文，含 reasoning 的 `encrypted_content` 思考签名与调用 ID
- compact 响应为 `{"id":"resp_...","object":"response.compaction","created_at":0,"output":[...],"usage":{...}}`：
  - `output` 先是原样保留部分之前的 user 消息：从最新向前累计到 64000 token，跨预算的一条只保留首尾文本并在中间写入 `…N tokens truncated…`，跳过以 `<environment_context>`、`<user_instructions>`、`<additional_context>`、`<skills`、`<token_budget>`、`<model_switch>` 开头的上下文消息
  - 最后是 compaction 项
  - `usage` 为生成摘要的用量，不调用上游时各项为 0
- 输入中的 compaction 项只展开最后一个：其前的条目保留，与原样条目中 user 消息文本相同的 user 消息各去掉一条，更早的 compaction 项丢弃；之后依次接摘要 user 轮（`Prior model work/tool state available.`、`MUST build on prior work; NEVER duplicate prior work.` 与 `<summary>` 包裹的摘要）、原样条目与 compaction 项之后的条目；`encrypted_content` 不是本服务生成的 JSON 时返回 400
- `POST /v1/responses` 以 `compaction_trigger` 结尾时按 compact 的方式压缩，响应 `output` 只有一个 compaction 项，`output_text` 为空：
  - 流式事件依次为 `response.created`、`response.in_progress`、`response.output_item.added`（`encrypted_content:""`）、`response.output_item.done` 与 `response.completed`，调用上游生成摘要时带 usage
  - 保存的响应不接续前序节点，续接上下文为 compact 输出的条目展开后的内容

### Anthropic Messages

`POST /v1/messages` 请求字段：

| 字段 | 类型与语义 |
| --- | --- |
| `model` | 必需模型 ID |
| `messages` | `{role,content}` 数组，role 为 `user`、`assistant`、`system` |
| `system` | string 或 text block 数组 |
| `max_tokens` | 正整数，省略时使用模型默认输出上限 |
| `stop_sequences` | string array |
| `stream` | boolean |
| `temperature`、`top_p`、`top_k` | 生成参数 |
| `tools`、`tool_choice` | custom/server tools、Anthropic 定义的客户端工具与 auto/none/any/named tool |
| `thinking` | `{type:"enabled",budget_tokens?:<INT>}`、`{type:"adaptive"}` 或 `{type:"disabled"}`，可选 `display:"summarized"` 或 `"omitted"` |
| `output_config` | `{effort?:"...",format?:{type:"json_schema",schema}}` |
| `context_management` | `{edits:[...]}`，见下文上下文管理 |

- `system` 消息以 `<system-reminder>` 包裹并入相邻的用户内容：前一条为 user 时追加在其末尾，否则并入下一条 user 消息、排在其 `tool_result` 之后，使函数调用之后紧跟函数结果
- `system`、`user` 与 `assistant` 消息中的 `tool_addition` 与 `tool_removal` 块按出现顺序增删声明的工具，块以 `tool` 给出一个工具或以 `tools` 给出多个，这两类块不进入对话内容：`tool_reference` 按 `name` 引用 `tools` 中的工具（含 `defer_loading` 工具，`tools` 中的工具都声明给上游），`tool_definition` 的 `definition` 加入工具列表，`tool_removal` 移除同名工具
- `output_config.format` 的 `json_schema` 设置结构化输出，其他 type 返回 `400 invalid_request_error`
- `thinking.type:"disabled"` 时使用模型最低思考档位，`output_config.effort` 不改变它；对话中途 `system` 消息的 `output_config.effort` 覆盖顶层的 `output_config.effort`，最后一个生效
- 已开始流式响应后，5xx 原因的流内 `error` 事件 `error.type` 为 `overloaded_error`，消息为真实原因
- `thinking.display:"omitted"` 时 thinking block 的正文为空，签名照常返回

message content 可以是 string 或 block 数组：

| block type | 字段 |
| --- | --- |
| `text` | `text` |
| `thinking` | `thinking`、`signature` |
| `redacted_thinking` | `data` |
| `image`、`document` | `source:{type,media_type,data,url,file_id,content}`；`document` 的 `title` 为附件给模型的名称，`context` 作为文档之前的文本 |
| `tool_use` | `id`、`name`、object `input` |
| `tool_result` | `tool_use_id`、`content`、`is_error` |
| `server_tool_use`、`mcp_tool_use` | `id`、`name`、`input`，`mcp_tool_use` 另有 `server_name` |
| `web_search_tool_result` | `tool_use_id`、`content:[{type:"web_search_result",url,title,encrypted_content,page_age}]` 或 `{type:"web_search_tool_result_error",error_code}` |
| `search_result` | `source`、`title`、`content` |
| `web_fetch_tool_result` | `tool_use_id`、`content:{type:"web_fetch_result",url,content:<document>}` 或错误对象 |
| `code_execution_tool_result`、`bash_code_execution_tool_result`、`text_editor_code_execution_tool_result`、`tool_search_tool_result`、`advisor_tool_result`、`mcp_tool_result` | `tool_use_id`、`content` |
| `compaction` | `content`、`encrypted_content` |
| `container_upload` | `file_id` |

`image` / `document` 的 source：

| source `type` | 处理 |
| --- | --- |
| `base64` | `media_type` 与 `data` |
| `url` | 非空 `url`；YouTube 链接作为视频引用，其他 http(s) URL 由服务下载为内联媒体，规则与 GenerateContent 的 `fileData` 相同 |
| `text`（document） | `data` 作为文本 |
| `content`（document） | 按原顺序展开字符串或 content block |
| `file` | `file_id` 引用 `/v1/files` 上传的文件，`container_upload` 相同 |

服务端工具历史块在原位置以文本续接：

- `server_tool_use` 与 `mcp_tool_use` 写为工具名与 input
- `web_fetch_tool_result` 写为 URL 并展开其中的 document，抓取失败时写为错误码
- `search_result` 写为标题、来源与正文
- 其余工具结果写为 block type 与 content JSON
- `code_execution_tool_result` 的 `code_execution_tool_result_error` 在 `error_code` 为 `execution_time_exceeded` 时回传为超时，其他错误码回传为失败并以错误码作为输出

`tool_result.is_error=true` 把合法 JSON content 包装为 `{"error":<CONTENT>}`；普通标量或数组结果包装为 `{"result":<CONTENT>}`。

custom tool 为 `{name,description,input_schema}`，可选 `type:"custom"`。server tool 字段：

| type | 规定的 name |
| --- | --- |
| `web_search_*` | `web_search` |
| `image_search` | `image_search` |
| `web_fetch_*` | `web_fetch` |
| `code_execution_*` | `code_execution` |
| `url_context` | `url_context` |
| `google_maps` | `google_maps` |

各类工具选项：

- `web_search_*` 的 `allowed_domains`、`blocked_domains` 与 `user_location` 写入搜索偏好，域名限制使用 `site:` 与 `-site:` 查询
- `web_fetch_*` 的 `allowed_domains` 与 `blocked_domains` 作为读取 URL 的域名范围（含子域名）写入系统指令
- 调用次数由上游决定，其余选项保持上游请求不变
- named `tool` 的 `tool_choice` 指定上表的 server tool 时为 `required`，本次只允许该工具
- `tool_search_tool_*`、`advisor_*` 与类型名含 `toolset` 的工具不声明到上游

Anthropic 定义的客户端工具以请求中的 `name` 声明为函数，描述与参数由服务固定，模型调用以 `tool_use` 返回由客户端执行：

| 工具类型 | 参数 |
| --- | --- |
| `bash_*` | `{command,restart}` |
| `text_editor_*` | `{command,path,file_text,old_str,new_str,insert_line,insert_text,view_range}` |
| `memory_*` | text editor 参数再加 `old_path`、`new_path` |

- `text_editor_20241022` 与 `text_editor_20250124` 的 command 另含 `undo_edit`
- `computer_20241022`、`computer_20250124`、`computer_20251124` 的说明写明 `display_width_px`×`display_height_px` 的屏幕尺寸，缺少时返回 `400 invalid_request_error`
- computer 参数为 `action`、`coordinate`、`start_coordinate`、`text`；`action` 取 `key`、`type`、`mouse_move`、`left_click`、`left_click_drag`、`right_click`、`middle_click`、`double_click`、`screenshot`、`cursor_position`
- `computer_20250124` 起另有 `triple_click`、`left_mouse_down`、`left_mouse_up`、`scroll`、`hold_key`、`wait` 与参数 `scroll_direction`、`scroll_amount`、`duration`、`key`
- `enable_zoom:true` 时另有 `zoom` 与参数 `region`

请求级 `mcp_servers:[{type:"url",name,url,authorization_token?,tool_configuration?:{enabled?,allowed_tools?}}]` 作为上游 MCP 服务器：

- `authorization_token` 以 `Authorization: Bearer` 发送，`enabled:false` 的服务器不发送
- `mcp_toolset` 的 `mcp_server_name` 必须是其中的服务器，`default_config` 与 `configs` 按工具启用情况得出允许列表
- 默认启用而单独停用部分工具时，服务经出口代理读取该服务器的 `tools/list`，允许全集中未停用的工具；`tools/list` 失败返回 400 并说明原因
- 上游的 MCP 调用输出为 `mcp_tool_use`（`server_name`、`name`、`input`）与 `mcp_tool_result`（`is_error`、`content`）块

上下文管理 `context_management.edits` 按数组顺序执行，token 数用内嵌 Gemma 3 分词模型在本地估算：

| edit type | 处理 |
| --- | --- |
| `clear_thinking_20251015` | 去掉最近 `keep.value` 个思考轮之前的思考块 |
| `clear_tool_uses_20250919` | 超过 `trigger` 时把较早的工具结果替换为 `[cleared]` |
| `compact_20260112` | 超过 `trigger.value` 时以摘要替换全部历史 |

- `clear_thinking_20251015`：`keep` 为 `{type:"thinking_turns",value:N}` 时，最近 N 个带 `thinking` 或 `redacted_thinking` 的 assistant 轮之前的这两类块从历史中去掉，其思考签名不发给上游；省略 `keep`、`"all"` 与 `{type:"all"}` 保留全部
- `clear_tool_uses_20250919`：
  - `trigger` 默认 `{type:"input_tokens",value:100000}`，`tool_uses` 按历史中的工具调用次数计
  - 超过时保留最近 `keep.value`（默认 3）次调用，更早且不在 `exclude_tools` 中的调用，`tool_result` 与 `mcp_tool_result` 的 content 替换为 `[cleared]`，其余服务端工具结果替换为 `[cleared]` text block
  - `clear_tool_inputs` 为 true 或包含该工具名时调用的 input 改为 `{}`
  - 清理的 token 少于 `clear_at_least.value` 时不清理
- `compact_20260112`：
  - 输入超过 `trigger.value`（默认 150000）时，请求的模型以 `instructions` 非流式生成摘要，省略时使用官方文档的摘要提示词，`tool_choice` 为 none，不沿用调用方的输出格式、输出上限与停止词
  - 摘要以 `<summary>` 包裹时取其中的文本，与 Responses 相同的摘要 user 轮替换全部历史后继续生成。响应 content 首个 block 为 `{type:"compaction",content:<摘要>,encrypted_content:null}`，`pause_after_compaction:true` 时只返回该块，stop reason 为 `compaction`
- 未知 edit type 与 `keep`、`trigger` 形状返回 `400 invalid_request_error`
- 带 `context_management` 时，非流式响应与流式 `message_delta` 输出 `context_management:{applied_edits:[...]}`，列出实际清理的编辑及其 `cleared_tool_uses` 或 `cleared_thinking_turns` 与 `cleared_input_tokens`：
  - 带 `compact_20260112` 时 `usage.iterations` 依次为压缩与生成的 `{type,input_tokens,output_tokens,cache_creation_input_tokens,cache_read_input_tokens}`，暂停时只有压缩一项、顶层 input 与 output 为 0
- 输入中最后一个 `compaction` 块之前的全部消息与块被丢弃，其 `content` 写为摘要 user 轮，块之后的内容照常续接
- `count_tokens` 执行清理编辑、不触发压缩，带 `context_management` 时另返回 `context_management:{original_input_tokens}`，为清理前的计数

server tool 接受对应 `type`、`name` 与任意工具选项（如 Claude Code WebSearch 的 `search_profile`），`description` 与 `input_schema` 不生效。`web_search_*`、`web_fetch_*` 与 `code_execution_*` 的 `name` 与规定的不同时，响应中的 `server_tool_use` 用请求声明的名字。

tool choice 接受省略、`{"type":"auto"}`、`{"type":"none"}`、`{"type":"any"}` 与 `{"type":"tool","name":"FUNCTION_NAME"}`。custom tool 的 `cache_control` 等客户端提示保留生成能力，`strict:true` 校验完整返回参数。

非流式响应：

```json
{
  "id": "msg_...",
  "type": "message",
  "role": "assistant",
  "model": "gemini-example",
  "content": [
    {"type":"thinking","thinking":"...","signature":"..."},
    {"type":"text","text":"...","citations":null},
    {"type":"tool_use","id":"call_01","name":"get_weather","input":{}}
  ],
  "stop_reason": "end_turn",
  "stop_sequence": null,
  "stop_details": null,
  "usage": {"input_tokens":10,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":0},"output_tokens":20,"server_tool_use":null,"service_tier":"standard","inference_geo":null},
  "container": null,
  "provider_model": "gemini-provider-id",
  "provider_finish_reason": "provider_19"
}
```

`stop_details`、`container` 与 `usage.inference_geo` 为 null；`usage.server_tool_use` 在发生网页搜索或网址读取时为 `{web_search_requests,web_fetch_requests}`，其余为 null；`usage.service_tier` 在上游用量报告 `priority` 时为 `priority`，其余为 `standard`。text block 带 `citations`，没有引用时为 null。

content 输出 block 为 `text`、`thinking`、`tool_use`、`server_tool_use`、`web_search_tool_result` 或 `compaction`；thinking block 总带 `signature`，签名不在该 block 上时为空字符串。stop reason 为 `end_turn`、`tool_use`、`stop_sequence`、`max_tokens`、`pause_turn`、`compaction` 或 `refusal`。

`POST /v1/messages/count_tokens` 接受同一 message/system/tools 输入并返回 `{"input_tokens":<INT>}`。它提供独立计数估算，PDF 等媒体请求的最终用量以生成响应 `usage.input_tokens` 为准。

Anthropic 响应中的媒体编码为 text block 中的 Markdown 链接：`MEDIA_OUTPUT=inline` 时为 data URL，`url` 时为本服务的 `/media/<文件名>` URL。代码编码为 fenced text。

Google Search 的输出：

- 每个去重查询生成一组 `server_tool_use` 和 `web_search_tool_result`，结果按 URL 去重，来源集合覆盖本次搜索的全部查询
- 声明 `web_search` 时请求上游返回服务端工具步骤，每组搜索块位于对应搜索调用步骤之后；来源随上游末尾的 grounding 到达，流式响应中开头思考之后的块等到 grounding 到达后按发生顺序写出，等待期间发送 `ping`
- 由 `GOOGLE_SEARCH` 或搜索型号启用、客户端没有声明 `web_search` 的流式响应实时写出正文，搜索块在 grounding 到达后写在正文之后，正文保持完整、不按引用区间拆分
- `usage.server_tool_use.web_search_requests` 记录上游报告的去重查询数

引用：

- grounding 中带正文区间的来源把搜索回答拆成多个 text block：被来源支撑的区间单独成块，`citations` 为 `[{"type":"web_search_result_location","url","title","encrypted_index","cited_text"}]`，`cited_text` 为该区间的回答正文，`encrypted_index` 与 `encrypted_content` 同样由本服务加密；其余正文的 `citations` 为 null
- 流式响应中带引用的块在 `content_block_start` 之后先以 `citations_delta{citation}` 逐条给出引用，再写出正文
- 其余引用在末尾追加 `Sources:` Markdown 列表

URL Context 读取的每个网址按首次出现生成一组 `server_tool_use`（`name:"web_fetch"`、`input:{"url":...}`）和 `web_fetch_tool_result`，`web_fetch_requests` 为读取的网址数：

| 读取状态 | `web_fetch_tool_result` content |
| --- | --- |
| 成功 | `{"type":"web_fetch_result","url":...,"retrieved_at":null,"content":{"type":"document","source":{"type":"text","media_type":"text/plain","data":""}}}` |
| `URL_RETRIEVAL_STATUS_UNSAFE` | `{"type":"web_fetch_tool_result_error","error_code":"url_not_allowed"}` |
| `URL_RETRIEVAL_STATUS_ERROR`、`URL_RETRIEVAL_STATUS_PAYWALL` | `error_code` 为 `url_not_accessible` |
| 其余状态 | `error_code` 为 `unavailable` |

- 读取成功时 document 的 `data` 为空，上游只返回读取状态

搜索来源的 `encrypted_content` 由本服务生成，保存上游返回的 URL、标题与可用摘要。

客户端回传的搜索块以文本续接：查询写为 `Web search: <query>`，配对结果追加到同一文本，每个来源写标题与 URL，能用当前 `PROXY_API_KEY` 解开的 `encrypted_content` 追加摘要；来自 Anthropic 服务或以其他 `PROXY_API_KEY` 生成的来源只保留标题与 URL。

错误结果写为 `Web search failed: <error_code>`；没有配对调用的结果与没有结果的调用（`pause_turn` 续接）分别单独成文。该字段用于本服务的多轮会话，和 Anthropic 服务的来源令牌分别使用。

Anthropic SSE：

| 事件 | payload |
| --- | --- |
| `message_start` | `{type,message:{id,type,role,content:[],model,stop_reason:null,stop_sequence:null,stop_details:null,usage:{input_tokens,cache_creation_input_tokens,cache_read_input_tokens,cache_creation,output_tokens,server_tool_use,service_tier,inference_geo},container:null}}` |
| `ping` | `{type:"ping"}` |
| `content_block_start` | `{type,index,content_block}` |
| `content_block_delta` | `{type,index,delta}` |
| `content_block_stop` | `{type,index}` |
| `message_delta` | `{type,delta:{stop_reason,stop_sequence,provider_finish_reason?},usage,context_management?}` |
| `message_stop` | `{type:"message_stop"}` |
| `error` | `{type:"error",error:{type,message}}` |

delta 联合类型为 `text_delta{text}`、`citations_delta{citation}`、`thinking_delta{thinking}`、`signature_delta{signature}`、`input_json_delta{partial_json}`、`compaction_delta{content,encrypted_content}`。各 block 的流式顺序：

- compaction block 在 `message_start` 之后以 index 0 输出，`content_block_start` 的 `content` 为 null，一个 `compaction_delta` 带完整摘要
- thinking block 的 `content_block_start` 带 `thinking:""` 与 `signature:""`，signature 在该 block 关闭前以 `signature_delta` 发送
- redacted thinking 使用一个 start/stop block
- tool_use 先发送空 input，再通过 `input_json_delta` 发送完整参数 JSON
- 搜索块在来源汇总后以完整的 start/stop block 输出，查询计数随最终 `message_delta.usage` 返回

### Gemini 声音

`/v1beta/voices` 与 Gemini API VoicesService 同形，字段为 snake_case。官网语音页的 MakerSuite `CreateVoice`、`ListVoices`、`GetVoice` 与 `DeleteVoice` 需要 Gemini API 付费层级的 API key，Google AI 方案账户不带 API key 调用时返回 400 `INVALID_ARGUMENT`；服务自己保存 prompted 与 replicated 声音，在预置音色上以风格提示生成语音：

| 操作 | 行为 |
| --- | --- |
| 创建 | `voice.type` 为 `prompted` 或 `replicated`；prompted 的 `prompted.input` 必填，`store` 省略或为 `true`，`prompted.base_voice`（也接受写在 `voice.base_voice`）指定 Remix 的基础预置音色名或已保存的自定义声音 ID，省略时按描述挑选音色；可选元数据（`display_name`、`description`、`language_code`、`region_code`、`accent`、`gender`、`pitch`、`persona`、`context`）一并保存并返回 |
| 挑选音色 | `gemini-flash-lite-latest` 从 Voice Design 模型的目录音色中排出最贴近描述的 3 个互不相同的音色，同一模型与描述的创建依次取下一个，排名保留到服务重启 |
| 试听 | 以描述为 SpeechMetadata style，在该音色上朗读文本模型按人设写的一句台词，`sample_audio` 为 24 kHz WAV |
| 保存 | `runtime/voices/<id>.json` 与 `<id>.wav`，ID 为 `voice_` 加 16 位十六进制 |
| 列出 | 自定义声音（最新的在前）后接 Voice Design 模型的目录音色（生成服务未启动时只有自定义声音），按 `language_code`、`region_code`、`accent`、`gender`、`pitch`、`persona`、`context`、`type` 与 `search` 筛选，`page_size` 默认 50、最多 1000 |
| 读取与删除 | `GET` 返回带 `sample_audio` 的声音，声音不存在时返回 404 `NOT_FOUND` |
| 复刻 | `gemini-flash-lite-latest` 听取样本录音，选出最接近的预置音色并写出英文描述，之后与 prompted 声音相同，`type` 为 `replicated` |
| 改写描述 | `POST /v1beta/voices:improvePrompt`，请求 `{"input":"<描述>"}`，响应 `{"input":"<改写后的描述>"}`，文本模型没有返回正文时原样返回描述 |

- 复刻请求的 `replicated.source_audio` 与 `replicated.consent_audio` 必填（`data` 为 Base64，`mime_type` 如 `audio/wav`），确认录音只检查存在；试听台词为 `Hi there! I am your newly replicated voice ready for text-to-speech.`
- Voice Design 模型为请求的 `voice.model`，省略时为目录中第一个带 `speech_metadata` 与 `speech_route` 能力的模型
- 自定义声音的 `base_voice` 是生成时使用的预置音色；Remix 请求在 `prompted.base_voice` 指定基础声音并在响应中保留，基础是自定义声音时沿用它的预置音色，新描述写在它的风格之后
- Gemini `voiceConfig.voice` 或 `prebuiltVoiceConfig.voiceName`、OpenAI Speech `voice` 与 Interactions `speech_config` 的 `voice` 引用自定义声音（可带 `voices/` 前缀）时，请求改写为它的预置音色，描述写在对应台词的 style 之前；多说话人请求只改写 speaker 与该说话人相同的台词；未保存的 `voice_...` 与 `voicekey_...` 写入 VoiceConfig field 5 发给上游

### Gemini Interactions

`POST /v1beta/interactions` 与 `POST /v1/interactions` 接受同一创建请求，通过 `x-goog-api-key`、Bearer 或 `key` 查询参数认证。

```json
{
  "model": "gemini-3.8-flash-tts",
  "input": [{"type":"user_input","content":[{
    "type":"text","text":"Have a wonderful day!",
    "annotations":[{"type":"speech_metadata","style":"cheerful and friendly"}]
  }]}],
  "response_format": {"type":"audio","mime_type":"audio/l16","sample_rate":24000},
  "generation_config": {"speech_config":[{"voice":"Kore"}]},
  "stream": true
}
```

| 字段 | 映射 |
| --- | --- |
| `input` | 字符串、单个内容块、内容块数组或步骤数组；内容类型为 `text`、`image`、`audio`、`video`、`document` |
| 媒体内容 | `data`（Base64）或 `uri`，可选 `mime_type`；图片与视频可选 `resolution`：`low`、`medium`、`high`、`ultra_high`；音频可选 `sample_rate`、`channels`；文档可选 `name` 作为附件文件名 |
| 视频处理 | `processing:"static"`、`"agentic"`、`"auto"` 或 `{type:"static",start_offset?,end_offset?,fps?}`；offset 为带 `s` 的 Duration 字符串，例如 `"2.5s"` |
| 音频处理 | `processing:"static"` 或 `{type:"static",start_offset?,end_offset?}` |
| 文档处理 | `processing:"static"` 或 `{type:"static",page_options?:{start_page?,end_page?,content_layers?},spreadsheet_options?:{visible_cells?,sheet_index?,content_layers?}}` |
| 输入步骤 | `user_input`、`system_input`、`model_output`、`thought`、`function_call`、`function_result`、`code_execution_call`、`code_execution_result` 与工具 call/result 步骤；`function_call` 的 `signature` 或其前 `thought` 步骤的 `signature` 作为该调用的思考签名 |
| `system_instruction` | 当前请求的系统指令 |
| `generation_config` | `temperature`、`top_p`、`top_k`、`max_output_tokens`、`seed`、`stop_sequences`、`thinking_level`、`thinking_summaries`、`speech_config`、`tool_choice`、`image_config:{aspect_ratio?,image_size?,background?,task?,person_generation?,prominent_people?}`、`transcription_config` |
| `response_format` | 单对象或数组：`{type:"text",mime_type?,schema?}`、JSON Schema 对象、`{type:"image",mime_type?,aspect_ratio?,image_size?,background?}`、`{type:"audio",mime_type?,sample_rate?,bit_rate?,delivery?}`、`{type:"video",aspect_ratio?,duration?,resolution?}` |
| `response_modalities` | `text`、`image`、`audio`、`video` 的数组；前三项对应 Gemini 输出模态，`video` 见 Omni Interaction |
| `response_mime_type` | `text/plain` 或 `application/json` |
| `safety_settings` | `[{type,threshold}]`，取值为小写的类别与阈值枚举名，如 `harassment`、`block_low_and_above` |
| 语音配置 | `speech_config:[{voice,language?}]` 或 `{speakers:[{speaker,voice}],mode?}` |
| 语音文本 | 文本块 `annotations` 中的 `{type:"speech_metadata",speaker?,style?}` |
| 函数与工具 | `tools:[{type:"function",name,description?,parameters?}]` 与内置工具；`tool_choice` 为 `auto`、`any`、`none`、`validated` 或 `{allowed_tools:{mode?,tools}}` |
| 内置工具 | `{type:"google_search",search_types?}`、`{type:"google_maps",latitude?,longitude?,enable_widget?}`、`{type:"computer_use",environment?,excluded_predefined_functions?}`、`{type:"mcp_server",name,url,headers?,allowed_tools?}`、`{type:"file_search",file_search_store_names,metadata_filter?,top_k?}`、`url_context`、`code_execution` |
| 请求设置 | `service_tier`、`labels`、`cached_content` |
| `agent` | `model` 为空时作为模型 ID，用于 Deep Research 等代理 |
| `agent_config` | `{type:"antigravity",model?,max_total_tokens?}`，`max_total_tokens` 为字符串或数字；`{type:"deep-research",thinking_summaries?,visualization?,collaborative_planning?}`，`thinking_summaries` 为 `auto` 或 `none`，`visualization` 为 `auto` 或 `off`；`type` 与 agent 的种类不一致或取值不在上述范围时返回 `400 INVALID_ARGUMENT` |
| `environment` | 已有环境 ID，或 `{type:"remote",sources?,network?,environment_id?}`：`sources` 为 `[{type,source?,target?,content?,encoding?}]`，`type` 取 `gcs`、`inline`、`repository`；`network` 为 `"disabled"` 或 `{allowlist}`，`allowlist` 为 `"disabled"` 或 `[{domain,transform?,credential?}]`，`transform` 为注入匹配请求的请求头 |
| 续接 | `previous_interaction_id`、`store` |

- 媒体内容的 `data` 与 `uri` 二选一，复用 Gemini 文件与内联媒体解析：省略 `mime_type` 时内联数据按内容识别类型，无法识别时返回 `400 INVALID_ARGUMENT`；`uri` 为外部 http(s) URL 时由服务下载为内联媒体，规则与 GenerateContent 的 `fileData` 相同；本服务 Gemini 文件接口返回的 `uri` 作为文件引用
- 函数结果通过 `call_id` 匹配历史调用，没有对应调用时使用自带的 `name`；`is_error:true` 的结果以 `{"error":<result>}` 发送上游；`code_execution_call` 与 `code_execution_result` 以代码块文本并入模型轮次；`google_search`、`url_context`、`google_maps`、`file_search` 与 `mcp_server_tool` 的 call 与 result 步骤作为服务端工具 Part 发送上游，`retrieval` 步骤不发送
- `processing_call` 和 `processing_result` 保留服务端媒体处理调用的 `id`、对应的 `call_id` 与各自的 `signature`，作为模型历史续接；流式响应按 `step.start`、`step.delta`、`step.stop` 发布，签名位于 delta
- 文本 `response_format` 带 `schema` 时请求结构化输出，不论 `mime_type` 为何都按 `application/json` 处理
- `response_format` 不带 `type` 或 `type` 为 JSON Schema 类型时，整个对象直接作为结构化输出 Schema
- 图片 `response_format` 的 `mime_type` 为 `image/jpeg`、`image/png` 或 `image/webp`，`background` 为 `auto`、`opaque` 或 `transparent`
  - Interaction 路径把 JPEG 与 PNG 原生透传给上游
  - 其余路径与其他格式的图片输出转为该格式，`image/svg+xml` 原样保留
- `system_input` 步骤的 `content`（文本内容块）按对话中途的系统消息写成 `<system-reminder>` 并入相邻的 user 轮；`removed_tools` 与 `added_tools` 在同一步骤内先撤下再加入，函数工具按名称、其余工具按类型匹配，加入已有的工具时替换原声明，对本次请求与 `previous_interaction_id` 续接链上之后的各轮持续有效
- `generation_config.image_config.task` 取 `upscale` 或 `svg_layering`：`upscale` 放大输入图片（`input` 只含图片，目标分辨率取 `2K`、`4K`、`8K`；`2K` 与 `4K` 档接受小于 1K、最小 16 px 的输入，`4K` 档对不超过约 2.1 MP 的输入放大 4 倍、超过的放大 2 倍，`8K` 档要求输入达到约 2K 或长边 ≥4096 px）；`svg_layering` 生成分层矢量图（`image/svg+xml`）与预览图；`image_size` 同时支持标准档位与自定义像素宽高（如 `768x512`）；`person_generation` 与 `prominent_people` 接受并忽略
- 图片内容块的 `annotations` 支持 `{type:"image_metadata",reference_type:"base_image"|"mask"}`，改写为紧邻图片的角色编辑说明发送上游
- `response_format` 中的图片比例、尺寸与背景优先于 `generation_config.image_config`；带 `response_format` 时不使用 `response_mime_type`；`response_modalities` 中的其他取值返回 `400 INVALID_ARGUMENT`
- `speech_config` 的 `language` 写入上游 SpeechConfig 的语言代码，多说话人 `mode` 为 `verbatim` 或 `conversational`
- `text_normalization` 接受，不生效，AI Studio 没有对应字段
- `speech_metadata` 保留说话人与风格
- `google_search.search_types` 取 `web_search`、`enterprise_web_search`、`image_search`，省略时为 web search；`google_maps` 的坐标写入检索位置；`computer_use.environment` 省略时为 `browser`；`mcp_server` 与 `file_search` 存在时响应带服务端工具步骤；`retrieval` 不发送上游；`tool_choice:"any"` 要求调用函数，`allowed_tools.tools` 限定可调用的函数
- `transcription_config` 的 `mode` 接受 `"smart"` / `"verbatim"` 字符串或嵌套对象 `{type, timestamp_granularities?, diarization_mode?, source_text?}`，也兼容顶层 `timestamp_granularities` 与 `diarization_mode`；含逐词时间或说话人时，`model_output` 文本带 `word_info` 类型的 `annotations`（无逐词时间时输出分段级 `word_info`）；多说话人相邻转录分段拼接按官网规则补空格并保持下标对齐
- `service_tier`、`labels` 与 Gemini GenerateContent 的 `serviceTier`、`labels` 相同；`cached_content` 引用显式缓存，缓存不存在或已过期时返回 `404 NOT_FOUND`
- MCP 调用输出为 `{type:"mcp_server_tool_call",id,name,server_name,arguments}`，结果为 `{type:"mcp_server_tool_result",call_id,result}`，`result` 为 MCP 内容项数组 `[{type:"text",text}|{type:"image"|"audio",data,mime_type}]`
- interaction 默认保存；`previous_interaction_id` 重建前序内容，指向同一 agent 的后台任务时改为以上游 interaction 续接（见[后台 Interaction 任务](#后台-interaction-任务)），`store:false` 仅返回本次响应，不能检索或续接；interaction 与 Responses 响应共用最多 256 个保存节点，超出时淘汰最早的节点，服务重启后保留

音频 `mime_type` 为 `audio/wav`、`audio/l16`、`audio/mp3`、`audio/ogg_opus`、`audio/alaw` 或 `audio/mulaw`，非流式默认 `audio/wav`，流式默认 `audio/l16`；上游返回 MP3（Lyria）且请求没有指定 `mime_type` 时与官方音乐文档一样原样返回 `audio/mpeg`，不带 `sample_rate` 与 `channels`。输出内容的 `mime_type` 依次为 `audio/wav`、`audio/l16`、`audio/mp3`、`audio/ogg`、`audio/alaw`、`audio/mulaw`，`sample_rate` 与 `channels` 为实际值。

- TTS 上游为 24 kHz、16-bit 小端、单声道 PCM，Lyria 返回 48 kHz 立体声 MP3，指定其他格式时先解码为 PCM；请求 `audio/mp3` 且未改采样率、未指定 `bit_rate` 时原样返回上游 MP3
- `sample_rate` 省略时使用上游采样率，指定时重采样；MP3 取 32、44.1、48 kHz，Ogg Opus 取 8、12、16、24、48 kHz，均为不低于目标采样率的最小值，超出时取最高值
- `bit_rate` 以 bit/s 计，用于 MP3（CBR 32000–320000 取最接近值，默认 192000）与 Opus
- 上游为 PCM 且不重采样时，`audio/l16`、`audio/alaw`、`audio/mulaw` 逐块输出，其余情况在音频汇总完成后发送一个完整块
- 请求同时含文本与音频而模型只能生成文本时按文本生成
- `delivery` 取任意值时都内联返回

创建请求在当前连接内执行；非流式 `background:true` 时先返回 `in_progress` 的 interaction 并关闭连接，生成在服务内继续，终态可经检索读取。

`webhook_config:{uris,user_metadata}` 随 `background:true` 使用，否则返回 `400 INVALID_ARGUMENT`，`uris` 为 http 或 https 地址。后台交互结束时服务向每个地址 POST `{type,version:"v1",timestamp,data:{id},user_metadata}`，请求头带 `webhook-id` 与 `webhook-timestamp`：

- `type` 按终态为 `interaction.completed`（含 `incomplete`）、`interaction.requires_action`、`interaction.failed`（`data` 另有 `error_code` 与 `error_message`）或 `interaction.cancelled`
- 应答不是 2xx 或 10 秒内没有应答时，从 1 秒起按倍数退避（间隔最长 1 小时）重试 24 小时

非流式响应包含 `id`、`object:"interaction"`、`model`、`created`、`updated`、`status`、`steps` 与 `usage`；以 `previous_interaction_id` 续接时同时带该字段，agent 运行结束时上游给出远程环境时带 `environment_id`。

`steps`：

- `model_output.content` 保存文本或媒体；带引用的文本内容含 `annotations`，每项为 `{type:"url_citation",url,title,start_index,end_index}`，下标为该段文本中的字节位置
- 音频位于 `{type:"audio",data,mime_type,sample_rate,channels}`；SDK 的 `output_audio` 与 `output_text` 从这些步骤读取
- 正文、图片与函数调用携带的思考签名作为其前 `thought` 步骤的 `signature` 输出，按步骤回传时签名回到其后第一个模型 Part
- 函数调用作为 `function_call` 步骤返回

状态：函数调用为 `requires_action`；正常生成与命中停止序列为 `completed`；输出限额与内容拦截为 `incomplete`。

`usage`：

- 包含 `total_input_tokens`、`total_cached_tokens`、`total_output_tokens`、`total_thought_tokens`、`total_tool_use_tokens` 与 `total_tokens`
- 上游给出模态细分时另有 `input_tokens_by_modality`、`cached_tokens_by_modality`、`output_tokens_by_modality`、`tool_use_tokens_by_modality`，元素为 `{modality,tokens}`，`modality` 为小写模态名
- 使用 Google Search 或 Google Maps 时 `grounding_tool_count` 按 `{type:"google_search"|"google_maps",count}` 给出调用次数

SSE 使用相同的事件名与 JSON `event_type`：`interaction.created` → `step.start` → `step.delta` → `step.stop` → `interaction.completed`。

- `background:true` 的流式与后台生成写入事件记录，每个事件带从 1 递增的 `event_id`；客户端断开后生成继续，`GET` 带 `stream=true` 与 `last_event_id` 从下一个事件继续读取
- 步骤以 `index` 对应；引用在其所在文本之后以 `{type:"text_annotation_delta",annotations}` 增量输出，音频增量为 `{type:"audio",data,mime_type,sample_rate,channels}`
- 函数调用步骤的 `step.start` 带 `id`、`name` 与空对象 `arguments:{}`，随后一条 `{type:"arguments_delta",arguments}` 增量以 JSON 字符串给出完整参数；非流式 `steps` 中的 `arguments` 为对象
- 服务端工具与代码执行步骤的 `step.start` 带除签名外的步骤内容，随后一条同类型的增量带参数或结果与 `signature`
- 10 秒无语义事件时发送 `: ping`；上游错误或缺失终态发送 `error` 事件并结束
- 客户端断开会取消上游生成
- 流开始前使用 Gemini HTTP 错误对象

`GET /v1beta/interactions/{id}` 返回创建时的完整 interaction：

- `include_input=true` 时 `steps` 先列出请求输入，字符串与连续的内容块合并为 `user_input` 步骤
- `stream=true` 时，`background:true` 创建的 interaction 从其事件记录输出：生成进行中时跟随到 `interaction.completed` 或 `error`，结束后输出完整记录；其他 interaction 按创建流的事件格式重放保存的内容
- 两种输出的每个事件都带递增的 `event_id`，查询参数 `last_event_id` 从其后的事件继续，不是正整数时返回 `400 INVALID_ARGUMENT`

`POST /v1beta/interactions/{id}/cancel` 返回该 interaction 的终态对象。`DELETE /v1beta/interactions/{id}` 返回 `{}`，之后检索返回 404 `NOT_FOUND`，作为 `previous_interaction_id` 或 Responses 的 `previous_response_id` 返回 400。`/v1` 前缀行为相同。

### Embeddings

`POST /v1/embeddings` 请求字段为 `model`、`input`，可选 `dimensions`、`encoding_format`。

`input` 是字符串或字符串数组，token 数组与空数组返回 400；`dimensions` 为正整数，写入每条请求的 `outputDimensionality`；`encoding_format` 为 `float`（默认）或 `base64`，`base64` 为小端 float32。

响应为 `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[...]}],"model":"<MODEL>","usage":{"prompt_tokens":N,"total_tokens":N}}`。

`:embedContent` 接受 `content`、`taskType`、`title`、`outputDimensionality`，返回 `{"embedding":{"values":[...]},"usageMetadata"?:{"promptTokenCount"}}`。

`:batchEmbedContents` 接受 `requests[]`，每项字段相同并可带与路径一致的 `model`，返回 `{"embeddings":[...],"usageMetadata"?:{"promptTokenCount"}}`；`promptTokenCount` 为上游 `tokenCount`，上游没有时省略。

字段同时接受 snake_case；缺 `content` 或 `model` 与路径不一致时返回 400 `INVALID_ARGUMENT`。

三个端点都经 Build 通道调用上游 `batchEmbedContents`，超过 100 条时按顺序分批并合并结果，上游 `tokenCount` 计为输入 token。Build 未启用或没有可调用账户时返回 404 `model_not_found` / `NOT_FOUND`。

### Gemini GenerateContent

`POST /v1beta/models/{model}:generateContent`、`:streamGenerateContent` 与 `:countTokens` 接受：

```json
{
  "contents": [{"role":"user","parts":[{"text":"Hello"}]}],
  "systemInstruction": {"role":"user","parts":[{"text":"Be concise"}]},
  "generationConfig": {},
  "tools": [],
  "toolConfig": {},
  "safetySettings": [{"category":"HARM_CATEGORY_HARASSMENT","threshold":"BLOCK_ONLY_HIGH"}]
}
```

请求体各层消息字段同时接受 proto 字段名与 lowerCamelCase 名，例如 `system_instruction`、`generation_config.response_mime_type`、`tools[].function_declarations`、`tool_config.function_calling_config` 和 `function_call`；同一层两种写法并存时使用驼峰字段。

`functionCall.args`、`functionResponse.response`、`parameters`、`parametersJsonSchema`、`responseSchema`、`responseJsonSchema` 与 `partMetadata` 的取值按原样使用，其中的键名不转换。

Content 字段为 `role` 与 `parts`。Part oneof：

| Part | 字段 |
| --- | --- |
| text/thought | `text`、可选 `thought`、`thoughtSignature` |
| inline data | `inlineData:{mimeType,data,displayName?}` |
| file data | `fileData:{mimeType?,fileUri,displayName}` |
| function call | `functionCall:{id,name,args}` |
| function response | `functionResponse:{id,name,response}` |
| server tool call | `toolCall:{id?,toolType,toolName?,args?}` |
| server tool response | `toolResponse:{id?,toolType?,response?}` |
| executable code | `executableCode:{language,code}` |
| code result | `codeExecutionResult:{outcome,output,error}` |

- 服务端工具步骤的 `toolType` 为 `GOOGLE_SEARCH_WEB`、`URL_CONTEXT`、`GOOGLE_MAPS`、`MEDIA_PROCESSING` 或 MCP 调用的 `CUSTOM`；MCP 调用的 `toolName` 为 `<服务器名>:<工具名>`，MCP 结果的 `response.call_tool_result_json` 为 MCP `CallToolResult` 的 JSON 文本
- 媒体 Part 可带 `mediaResolution:{level}`，`level` 为 `MEDIA_RESOLUTION_LOW`、`MEDIA_RESOLUTION_MEDIUM`、`MEDIA_RESOLUTION_HIGH` 或 `MEDIA_RESOLUTION_ULTRA_HIGH`
  - 模型支持按附件设置分辨率（能力码 108）时逐个附件发送
  - 其余模型使用所有 Part 共同的分辨率
- 媒体 Part 可带以下选取范围，页码与工作表序号从 1 起，页码范围含两端：
  - `documentMetadata:{startPage?,endPage?,contentLayers?}`：PDF 等文档的页码范围
  - `spreadsheetMetadata:{visibleCells?,sheetIndex?,contentLayers?}`：电子表格的工作表与单元格
  - `audioMetadata:{startOffset?,endOffset?}`：音频的起止时间
- `inlineData.displayName` 与 `fileData.displayName` 作为附件文件名发送，代码执行按该文件名读取附件

不含数据字段且没有 `thoughtSignature` 的 Part 跳过发送；同一 Part 含多个数据字段时返回 `400 INVALID_ARGUMENT`。`fileData.fileUri` 的取值：

| `fileUri` | 处理 |
| --- | --- |
| YouTube 链接 | 外部视频 |
| 本服务 `/upload/v1beta/files` 返回的文件 URI 或 `/v1/files` 文件 ID | 文件引用 |
| 其他 http(s) URL | 服务下载为内联媒体 |
| 其他 Gemini Files API URI | 跳过下载 |

外部 URL 下载规则：

- 同一请求内只下载一次，不同 URL 最多 4 个同时下载，上限 512 MiB
- MIME 依次取响应 `Content-Type`、`mimeType` 与内容识别
- 主机或任一重定向目标解析到本机、私网、链路本地、组播或未指定地址时不连接，按下载失败处理
- 下载失败返回带 URL 与原因的 `400 INVALID_ARGUMENT`
- `:countTokens` 同样先下载外部 URL 再计数

视频 Part 可设置 `mediaProcessing` 为 `STATIC`、`AGENTIC`、`AUTO` 或 `MEDIA_PROCESSING_UNSPECIFIED`，省略时与官网未改动视频设置时相同：

| 模型目录 | 发送的处理方式 |
| --- | --- |
| field 82 含 `107`（如 `gemini-helium`） | `AUTO` |
| field 82 含 `69` | `AGENTIC` |
| 主能力码同时含 `69` 与 `107`，field 82 都不含 | `STATIC` |
| 其余 | 不发送，上游按 `STATIC` 处理 |

- 省略 `mediaProcessing` 而设置了 `videoMetadata` 时，默认为 `AUTO` 或 `AGENTIC` 的模型改用 `STATIC`，截取与帧率只在 `STATIC` 下有效
- `AUTO` 由上游按视频长度选择 `STATIC` 或 `AGENTIC`，不支持它的模型按默认方式处理
- `STATIC` 适用于全部模型；主能力码没有 `69` 的模型不发送这个值，上游对它返回 400
- `AGENTIC` 使用模型目录的 `agentic_video` 能力，并返回 `toolType:"MEDIA_PROCESSING"` 的服务端 `toolCall` 与 `toolResponse`；调用标识与 `thoughtSignature` 随完整模型 Part 一起用于下一轮历史

静态视频的 `videoMetadata` 可设置 `startOffset`、`endOffset` 与 `fps`，与该 Part 的视频附件一起参与生成及 token 计数：

- offset 为非负秒数 Duration 字符串，支持最多九位小数，例如 `"2.5s"`
- 起点的 `"0s"` 保留，终点的 `"0s"` 按没有设置处理，终点须晚于起点
- FPS 范围为 `(0,24]`
- 静态参数与 `AGENTIC` 互斥
- `contentLayers` 在上游没有对应字段，不发送

例如：

```json
{
  "fileData": {"mimeType":"video/*","fileUri":"https://www.youtube.com/watch?v=<VIDEO_ID>"},
  "mediaProcessing": "STATIC",
  "videoMetadata": {"startOffset":"2s","endOffset":"4s","fps":0.5}
}
```

视频与音频截取、文档页码、工作表选区、`AGENTIC` 与媒体处理历史适用于上游使用 GenerateContent 的模型。使用原生 CreateInteractionStream、CreateInteraction 或 CreateDecision 的模型的附件消息没有对应字段，附件整份发送，设置按下表处理：

| 设置 | 处理 |
| --- | --- |
| 视频与音频的起止时间、文档的页码与内容层、单元格范围 | 在该附件之后加一句说明，如 `When answering, read only pages 2 to 3 of the document above and ignore the rest of it.` |
| `mediaProcessing` | 按默认方式处理 |
| 不高于 1 的 `fps` | 不发送 |
| 高于 1 的 `fps` | 返回 400，这些模型漏掉短暂出现的画面 |
| 第 2 张及以后的工作表、只指定工作表、`FORMULAS`、`VISUAL` | 返回 400，上游把各工作表的单元格内容连在一起交给模型 |

`generationConfig` 全字段：

| 类别 | 字段 |
| --- | --- |
| sampling | `temperature`、`topP`、`topK`、`frequencyPenalty`、`presencePenalty`、`seed` |
| media | `mediaResolution`：`MEDIA_RESOLUTION_LOW`、`MEDIA_RESOLUTION_MEDIUM`、`MEDIA_RESOLUTION_HIGH` |
| output limits | `candidateCount`、`maxOutputTokens`、`stopSequences` |
| log probabilities | `responseLogprobs`、`logprobs` |
| structured output | `responseMimeType`、`responseSchema`、`responseJsonSchema`、`responseFormat.text` |
| modalities | `responseModalities` |
| image | `imageConfig:{aspectRatio,imageSize,background,task,personGeneration,prominentPeople,outputMimeType,outputCompressionQuality,imageOutputOptions}`、`responseFormat.image` |
| audio | `responseFormat.audio:{mimeType?,sampleRate?,bitRate?,delivery?}` |
| thinking | `thinkingConfig:{thinkingBudget,thinkingLevel,includeThoughts}` |
| transcription | `audioTranscriptionConfig:{languageCodes,customVocabulary,adaptationPhrases,wordTimestamp,diarization,languageAuto,languageHints,mode,sourceText}` |
| civic answers | `enableEnhancedCivicAnswers` |
| speech | `speechConfig` |

`thinkingConfig.includeThoughts` 为 `true` 时输出 `thought:true` 的思考 Part，省略或为 `false` 时不输出思考正文；思考签名照常随 Part 返回，`thoughtsTokenCount` 照常统计。`thinkingConfig.thinkingBudget` 为 `-1`（动态思考）时使用模型默认思考设置，与模型名后缀 `(-1)` 相同。

`responseFormat` 取单个对象 `{text?,image?,audio?}` 或这类对象的数组：

| 项 | 取值 | 发送方式 |
| --- | --- | --- |
| `text.mimeType` | `application/json`、`text/plain` 或 `APPLICATION_JSON`、`TEXT_PLAIN` | 与 `text.schema` 一起按 `responseMimeType` 与 `responseJsonSchema` 发送 |
| `image.aspectRatio` | `ASPECT_RATIO_SIXTEEN_BY_NINE` 这类枚举名或 `16:9` | 按 `imageConfig` 发送 |
| `image.imageSize` | `IMAGE_SIZE_FIVE_TWELVE`、`IMAGE_SIZE_ONE_K`、`IMAGE_SIZE_TWO_K`、`IMAGE_SIZE_FOUR_K`、`IMAGE_SIZE_EIGHT_K` 或 `512`、`1K`、`2K`、`4K`、`8K` | 按 `imageConfig` 发送 |
| `image.background` | `AUTO`、`OPAQUE`、`TRANSPARENT`，不分大小写，可带 `BACKGROUND_` 前缀 | 按 `imageConfig` 发送 |
| `image.mimeType` | `IMAGE_JPEG`、`IMAGE_PNG`、`IMAGE_WEBP`（也接受 `image/jpeg`、`image/png`、`image/webp`） | 见表下 |
| `audio` | 见下文 | 决定输出音频的编码 |

设置 `image.mimeType` 时，Interaction 路径把 JPEG 与 PNG 写入 `ImageResponseFormat` field 1；非原生格式或走 `GenerateContent` 通道时，在流式与非流式响应层转码。其他取值返回 `400 INVALID_ARGUMENT`。

`image.delivery` 或 `audio.delivery` 为 `URI` 时：

- 对应的输出图片或音频上传为 Files API 文件，候选 Part 为 `{"fileData":{"mimeType","fileUri":"https://generativelanguage.googleapis.com/v1beta/files/<id>"}}`
- 文件按 `GET /v1beta/files/{id}` 查询、按 `:download` 下载，也可直接作为后续请求的 `fileData.fileUri`
- 音频以 URI 交付时，流式请求同样在结束时输出一个合并的音频
- 上传失败时以该错误结束生成

其他 `delivery` 取值内联返回。

`responseJsonSchema` 与 `responseFormat.text.schema` 原样作为 JSON Schema 使用，`additionalProperties`、`prefixItems`、`propertyNames`、数值枚举与 `type:"null"` 都保留；含 Playground Schema 无法表达的约束时请求经 Build 通道以 `responseFormat.text` 发送。`responseSchema` 按 OpenAPI Schema 子集处理。

`responseFormat.audio.mimeType` 取 `AUDIO_WAV`、`AUDIO_L16`、`AUDIO_MP3`、`AUDIO_OGG_OPUS`、`AUDIO_ALAW`、`AUDIO_MULAW`，省略时为 `AUDIO_WAV`，其他取值返回 `400 INVALID_ARGUMENT`。

- 非流式输出把全部音频合并为一个 `inlineData`；WAV 为 RIFF WAVE，其他编码的 MIME 带 `rate` 与 `channels` 参数，例如 `audio/mp3;rate=32000;channels=1`
- `sampleRate` 与上游采样率不同时重采样，`bitRate` 用于 MP3 与 Opus
- 流式请求中 `AUDIO_L16`、`AUDIO_ALAW`、`AUDIO_MULAW` 在采样率不变时逐块输出，其他格式在结束时输出一个合并的音频块

`audioTranscriptionConfig` 的 `wordTimestamp` 输出逐词时间，`diarization` 输出说话人，`mode:"SMART"` 使用智能转录，`sourceText` 在 SMART 模式下传入待语音改写或删除的原文，`languageCodes` 与 `customVocabulary` 设置语言代码与自定义词表（弃用的 `languageHints.languageCodes` 与 `adaptationPhrases` 合并到这两项发出，`languageAuto` 省略按默认自动检测处理）。`enableEnhancedCivicAnswers` 经 Build 通道发送；Playground 通道的非图像请求固定开启该选项。

`candidateCount` 取省略、`0` 或 `1` 至 `8`，大于 1 时按[一次生成多个回答](#7-公开端点状态映射与实现)的规则处理。候选 0 沿用请求 ID，候选 i 的请求 ID 为 `<id>-<i>`。用量中按一次计的字段为 `promptTokenCount` 与 `cachedContentTokenCount`。

`frequencyPenalty`、`presencePenalty`、`responseLogprobs` 与 `logprobs` 接受任意值，不发送上游，响应不含 logprobs。

`responseMimeType` 为 `text/x.enum` 时按 `application/json` 与请求的枚举 Schema 发送，正文去掉 JSON 引号后一次输出；Build 通道原样发送。

`responseModalities` 接受 `TEXT`、`IMAGE`、`AUDIO`、`VIDEO` 与 `MODALITY_UNSPECIFIED`，`MODALITY_UNSPECIFIED` 不发送，只含该值时按省略处理，`VIDEO` 按 Omni Interaction 的视频输出格式处理；请求的模态先与模型可生成的模态取交集：TTS 与音乐模型为 `AUDIO`，图像模型为 `IMAGE`、`TEXT`，其他模型为 `TEXT`；没有交集时保持原样，此时 `AUDIO` 与其他模态同时出现返回参数错误。

图像模型省略模态时发送 `[IMAGE,TEXT]`，仅请求 `IMAGE` 时发送 `[IMAGE]`；`imageConfig` 保留显式宽高比、尺寸（标准档位或自定义像素宽高 `WIDTHxHEIGHT`）与任务（`UPSCALE`、`SVG_LAYERING`；`UPSCALE` 的 `2K` 与 `4K` 档接受小于 1K、最小 16 px 的输入，`4K` 档对不超过约 2.1 MP 的输入放大 4 倍、超过的放大 2 倍，`8K` 档要求输入达到约 2K 或长边 ≥4096 px）；支持输出分辨率的模型省略尺寸时使用模型目录给出的默认分辨率（Nano Banana 3 为 `2K`），目录没有给出时为 `1K`，`imageSize` 为 `auto` 时不发送尺寸，由模型决定；`background` 只对模型目录能力码含 `102` 的模型发送；`outputMimeType`、`imageOutputOptions.{mimeType,compressionQuality}` 与 `outputCompressionQuality` 对 `image/png`/`image/jpeg` 原生透传并在需要时按格式与质量转码（支持 `image/webp`，`image/svg+xml` 原样输出）；`personGeneration` 与 `prominentPeople` 接受并忽略；图片 Part 的 `imageMetadata.referenceType`（`BASE_IMAGE`、`MASK`）改写为紧邻图片的角色编辑说明发送上游。

- `speechConfig.voiceConfig` 与 `multiSpeakerVoiceConfig` 互斥
  - `voiceConfig` 没有给出声音时使用模型的默认音色
  - `multiSpeakerVoiceConfig` 的每个说话人条目必须提供非空 `speaker` 与 `voiceConfig.prebuiltVoiceConfig.voiceName`，`mode` 可选 `VERBATIM` 或 `CONVERSATIONAL`
  - `textNormalization` 接受，不生效，AI Studio 没有对应字段
- 文本 part 的 `speechMetadata`（或 `speech_metadata`）`{speaker,style}` 写入 Part field 41
- 能力码 85 的模型要求多说话人配置恰好两人、每段文字标出其中一人，文字逐字朗读。服务把未带 speaker 的文字按行拆成分段，每句都归到一位说话人，不因写法返回错误：
  - `名字: 台词` 开始新分段，续行并入上一分段；名字不分大小写，冒号可为全角，可带列表符号、Markdown 加粗与斜体；名字后括号里的内容（`Joe (laughing):`、`Jane [calm]:`）是这一句的风格
  - 不在配置中的名字依次分给没有台词的说话人，出现次数多的优先；没有空位时，台词由上一位说话人朗读，名字不念。`speechMetadata.speaker` 按同样的规则处理
  - `Style:`、`Pace:`、`Scene:`、`语气：`、`场景：` 这类说明行不朗读，作为其后各句的风格；`SFX:` 与 3.8 TTS 支持的 132 种语言中同义的标题（`Стиль:`、`Tonfall:`、`말투:`）相同，标题可带编号、括号、并列的几项与说话人的名字（`Scene 2:`、`[Стиль: шёпотом]`、`Tone & Pace:`、`Jane's tone:`）
  - 标题读起来是一句话时照常朗读（`I love your style:`、`他的语气很冲：`）；标题也是人名或日常用词时（`Stimmung:`、`Настроение:`），只在后面是简短的描述时当作说明，后面是一句话或数字时照常朗读；其他标题的行照常朗读
  - 首个说话人之前的要求、标题、备注与 Markdown 小节同样作为风格；带时间或比分的句子（`At 10:30 in a cafe.`）在这些说明之后也作为风格，写在最前面时照常朗读
  - 对话中间的标题、备注与步骤（`Note:`、`Chapter 2:`、`Step 1:`）连同标题一起朗读；冒号两侧都是数字的时间、比分与网址不当作名字
  - 没有说话人标记的文字由第一位说话人朗读。其中只有一行带冒号标题时：标题在首行（`Tom: Hi.`），或名字后、台词开头用括号写了语气的（`Tom (laughing): Hi.`、`Tom: [laughs] Hi.`），按说话人处理，名字不念；标题在句子之后的（`Hello.` 之后的 `Price: 100 dollars.`）连同标题整段朗读
  - 没有说话人标记或只用一个声音时，`## Transcript:`、`#### TRANSCRIPT` 这类标题之前的内容作为风格，只朗读标题之后的台词；标题之后没有台词时按原文朗读
  - 只配置一位说话人时补上第二位：取文字中的另一个名字，音色为目录默认音色，与第一位相同时为 `Zephyr`
- 旧 TTS 模型把 `speechMetadata` 写回文字：带说话人时为 `speaker: [style] 台词`，不带时 `style` 写在 `## Transcript:` 之前
- `audioTranscriptionConfig.mode:"SMART"` 与 `wordTimestamp` 或 `diarization` 互斥；language code `detect` 归一为空自动检测

单声音 speech config：

```json
{"voiceConfig":{"prebuiltVoiceConfig":{"voiceName":"Kore"}}}
```

多说话人：

```json
{
  "multiSpeakerVoiceConfig": {
    "speakerVoiceConfigs": [{
      "speaker": "Speaker A",
      "voiceConfig": {"prebuiltVoiceConfig":{"voiceName":"Kore"}}
    }]
  }
}
```

tool group 字段：

| 工具 | 字段 |
| --- | --- |
| functions | `functionDeclarations:[{name,description,parameters,parametersJsonSchema,response,responseJsonSchema}]` |
| search | `googleSearch` 或 `googleSearchRetrieval` |
| URL | `urlContext` |
| code | `codeExecution` |
| maps | `googleMaps:{enableWidget?}` |
| image search | `imageSearch` |
| computer use | `computerUse:{environment,excludedPredefinedFunctions?,disabledSafetyPolicies?,enablePromptInjectionDetection?}` |
| MCP | `mcpServers:[{name,streamableHttpTransport:{url,headers?,timeout?,sseReadTimeout?,terminateOnClose?}}]` |
| file search | `fileSearch:{fileSearchStoreNames,metadataFilter?,topK?}` |

- `response` 与 `responseJsonSchema` 描述函数返回值，只经 Build 通道以 `responseJsonSchema` 发送，Playground 通道没有对应字段
- `googleSearch.searchTypes` 可以包含 `webSearch` 与 `imageSearch` 空对象；未提供或两项均未启用时默认 web search；`timeRangeFilter.startTime/endTime` 使用 RFC 3339 Nano
- `googleSearchRetrieval` 映射为 web search，`dynamicRetrievalConfig` 不发送上游
- `googleMaps.enableWidget` 为 `true` 时 `groundingMetadata` 带 `googleMapsWidgetContextToken`；`toolConfig.retrievalConfig:{latLng:{latitude,longitude},languageCode}` 为地图与搜索提供位置与语言
- `computerUse.environment` 为 `ENVIRONMENT_BROWSER` 或省略时，两个通道都可使用
- `computerUse.environment` 为 `ENVIRONMENT_MOBILE` 或 `ENVIRONMENT_DESKTOP` 时，Playground 通道改为声明该环境的预置函数，函数名与参数同 Gemini API 文档，`excludedPredefinedFunctions` 列出的不声明
- `computerUse` 的 `disabledSafetyPolicies` 与 `enablePromptInjectionDetection` 经 Build 通道发送
- MCP 服务器由上游连接并调用，`toolConfig.includeServerSideToolInvocations:true` 时响应带 `toolType:"CUSTOM"` 的调用与结果 Part
- `fileSearch` 按原样经 Build 通道发送，上游拒绝时返回上游错误
- tool choice 位于 `toolConfig.functionCallingConfig:{mode,allowedFunctionNames}`，接受 `AUTO`、`NONE`、`ANY`、`VALIDATED` 与按 `AUTO` 处理的 `MODE_UNSPECIFIED`；`allowedFunctionNames` 使用已声明函数的子集

`:countTokens` 也接受把生成请求放在 `generateContentRequest`（或 `generate_content_request`）中的包装形式，按其中的 `contents`、`systemInstruction` 与 `tools` 计数。

`systemInstruction` 的各 Part：

- 文本 Part 作为系统指令的独立分段发送
- 图片与文件 Part 移到首个 user 轮开头
- 函数调用与函数结果各以 Gemini API JSON 文本（如 `{"functionCall":{"args":{"city":"Paris"},"name":"get_weather"}}`）作为一个分段

`contents` 中 `role` 为 `system` 或 `developer` 的轮按 `systemInstruction` 的方式把函数调用与函数结果转为 JSON 文本，图片与文件移到首个 user 轮开头；文本在首个对话轮之前时并入系统指令，在对话中途时以 `<system-reminder>` 包裹并入相邻的 user 轮。

`serviceTier` 取 `standard`、`flex`、`priority`，`store:false` 与 `labels` 经 Build 通道发送；`safetySettings` 中的 `HARM_CATEGORY_JAILBREAK` 同样经 Build 通道发送。Build 通道响应的 `usageMetadata.serviceTier` 为上游实际使用的等级。

`cachedContent` 引用本服务 `cachedContents` 接口创建的显式缓存：缓存的系统指令、内容与工具排在请求之前，请求未设置工具调用方式时沿用缓存的 `toolConfig`。缓存不存在或已过期时生成、计数与 Interactions 请求返回 `404 NOT_FOUND`，不发送上游。

`:countTokens` 返回：

```json
{"totalTokens": 20, "systemInstructionsTokens": {"partTokens": [4]}, "contentTokens": [{"partTokens": [2], "roleTokens": 1}, {"partTokens": [1], "roleTokens": 1}, {"partTokens": [7, 3], "roleTokens": 1}], "promptTokensDetails": [{"modality":"TEXT","tokenCount":20}]}
```

- `systemInstructionsTokens.partTokens` 为系统指令各 Part 的 token 数，没有系统指令时为 `{}`
- `contentTokens` 按请求顺序列出各 content 的 `partTokens` 与 `roleTokens`
- 带工具时 `toolTokens` 按请求顺序列出各工具，函数声明工具为 `{functionDeclarationTokens}`，其他工具为 `{}`
- `promptTokensDetails` 为上游给出的模态细分
- 引用显式缓存时，`systemInstructionsTokens`、`contentTokens` 与 `toolTokens` 只含请求自身的内容，`cachedContentTokenCount` 与 `cacheTokensDetails` 为缓存部分的 token 数与模态细分，`totalTokens` 与 `promptTokensDetails` 包含缓存部分
- Playground 目录没有的模型经 Build 通道的 `countTokens` 计数

#### 显式缓存

| 方法 | 路径 | 结果 |
| --- | --- | --- |
| `POST` | `/v1beta/cachedContents` | 创建，返回 CachedContent |
| `GET` | `/v1beta/cachedContents` | 按创建时间从新到旧分页列出，`pageSize` 默认 10、最大 1000 |
| `GET` | `/v1beta/cachedContents/{id}` | 返回 CachedContent |
| `PATCH` | `/v1beta/cachedContents/{id}` | 按 `updateMask` 更新过期时间与显示名称 |
| `DELETE` | `/v1beta/cachedContents/{id}` | 删除，返回 `{}` |

创建请求为 `{model,displayName?,systemInstruction?,contents?,tools?,toolConfig?,ttl?|expireTime?}`：

- `ttl` 为正的 Duration 字符串，例如 `"600s"`；两者都省略时存活 1 小时
- 创建与更新请求同时给出 `ttl` 与 `expireTime` 时返回 `400 INVALID_ARGUMENT`
- `expireTime` 早于当前时间的缓存创建或更新后即过期

CachedContent 为 `{name:"cachedContents/<id>",model,displayName?,createTime,updateTime,expireTime,usageMetadata:{totalTokenCount}}`，`totalTokenCount` 为创建时对缓存内容的计数。

`PATCH` 的查询参数 `updateMask` 为逗号分隔的字段名，只更新其中列出的字段：

- `ttl`、`expireTime`（也接受 `expire_time`、`expiration`）更新过期时间，`displayName`（也接受 `display_name`）更新显示名称
- 列出过期时间而请求没有 `ttl` 或 `expireTime`、或列出其他字段时返回 `400 INVALID_ARGUMENT`
- 省略 `updateMask` 时更新请求中出现的这些字段，两者都没有时返回 `400 INVALID_ARGUMENT`

存储与用量：

- 缓存保存在服务进程内存中，重启后失效
- 生成请求每次发送缓存的完整内容，`promptTokenCount` 包含缓存部分
- `usageMetadata.cachedContentTokenCount` 与 `cacheTokensDetails`、Interactions 的 `usage.total_cached_tokens` 与 `cached_tokens_by_modality` 为缓存的 token 数与模态细分；上游隐式缓存命中更多时取上游的值

读取、更新与删除未知或已过期的资源名返回 `403 PERMISSION_DENIED`（`CachedContent not found (or permission denied)`）。分页列表的 `pageToken` 取上一页的 `nextPageToken`。

非流式生成响应：

```json
{
  "candidates": [{
    "content": {"parts":[],"role":"model"},
    "finishReason": "STOP",
    "index": 0,
    "finishMessage": "...",
    "citationMetadata": {},
    "groundingMetadata": {}
  }],
  "usageMetadata": {
    "promptTokenCount": 10,
    "candidatesTokenCount": 20,
    "totalTokenCount": 35,
    "thoughtsTokenCount": 5
  },
  "modelVersion": "gemini-provider-id",
  "responseId": "request-id",
  "turnToken": "v1_..."
}
```

响应字段：

| 字段 | Build 通道 | Playground 通道 |
| --- | --- | --- |
| `modelVersion` | 上游响应的 `modelVersion` | 目录模型 ID |
| `responseId` | 上游响应的 `responseId` | turnToken 的 field 2 |
| `turnToken` | 上游轮次令牌 | 上游轮次令牌 |
| `debugInfo` | 非流式响应带上游值 | 无 |
| `detailedFinishReason` | 候选结束时带上游值 | 无 |

- `modelVersion` 为生成所用的模型，以 `gemini-flash-latest` 等别名请求时为别名当前指向的模型
- `responseId` 在上游没有给出时为本服务请求 ID
- `finishReason` 使用 Gemini API 的枚举名，包括 `MISSING_THOUGHT_SIGNATURE`、`MALFORMED_RESPONSE` 与 `CONTINUATION`；Build 通道返回的其他枚举名原样输出，Playground 未知编号输出 `OTHER`
- `finishMessage` 为上游给出的结束说明，例如上游过滤生成结果时的原因；没有上游说明且结束原因为 `OTHER` 时写入 `AI Studio finish reason <编号>`
- 候选带 `safetyRatings:[{category,probability,blocked?}]`，输入被拦截时 `promptFeedback` 同样带 `safetyRatings`
- 候选没有输出 Part 时省略 `content`
- 非流式候选同时返回 `groundingMetadata` 与上游引用的 `citationMetadata`

多候选：

- `candidateCount` 大于 1 时，`candidates` 按 `index` 0 到 n-1 排列，各自携带 `finishReason`
- `:streamGenerateContent` 按到达顺序输出各候选的增量块，每块只含一个带 `index` 的候选
- 最后一块列出全部候选（有候选失败时为已完成的候选，其后是错误；其中一个候选被上游按输入拦截时，最后一块只有 `promptFeedback`），各自带该候选上游结束帧中的 `content`、`finishReason` 与该候选的 `groundingMetadata`、`citationMetadata`，并带合计的 `usageMetadata`

输出 Part 使用与输入相同的 `text`、`thought`、`thoughtSignature`、`inlineData`、`fileData`、`functionCall`、`toolCall`、`toolResponse`、`executableCode`、`codeExecutionResult`。转录文本可以携带：

```json
{
  "text": "Hello.",
  "audioTranscription": {
    "text": "Hello.",
    "speakerLabel": "spk:0",
    "words": [{"word":"Hello.","startOffset":"0.200s","endOffset":"0.800s"}]
  }
}
```

`groundingMetadata` 字段为 `searchEntryPoint`、`groundingChunks`、`groundingSupports`、`retrievalMetadata`、`webSearchQueries`、`googleMapsWidgetContextToken`，只在有搜索、检索或地图依据时输出：

| 字段 | 内容 |
| --- | --- |
| `searchEntryPoint` | `renderedContent`、`sdkBlob` |
| `groundingChunks` 元素 | oneof `web:{uri,title,domain?,siteName?,searchResultMapping?}`、`image:{sourceUri,imageUri,title,domain}`、`retrievedContext:{uri,title,text}` 或 `maps:{uri,title,text,placeId,placeAnswerSources?}` |
| `groundingSupports` 元素 | `segment:{partIndex,startIndex,endIndex,text}`（值为 0 的下标省略）、`groundingChunkIndices`、可选 `confidenceScores` 与图片搜索结果对应的 `renderedParts` |
| `retrievalMetadata` | `googleSearchDynamicRetrievalScore` |

- Build 通道上游给出的 chunk `origin`、`referenceId` 与 support `origin` 原样输出
- 图片搜索的检索词写入 `imageSearchQueries`
- `citationMetadata.citationSources` 的元素包含 `uri`、`title`、`startIndex`、`endIndex` 与可选 `license`
- URL Context 读取的网址写入候选的 `urlContextMetadata.urlMetadata[]`，元素为 `retrievedUrl` 与 `urlRetrievalStatus`；Build 通道取自上游 `urlContextMetadata`，Playground 通道取自 `URL_CONTEXT` 工具结果

非流式结果合并相邻、同类且无签名边界的正文或思考片段。工具、媒体与带转录元数据的 Part 保持独立；独立签名附着于前一未签名 Part，缺少可附着内容时用 `{"text":"","thoughtSignature":"..."}` 承载。

`:streamGenerateContent` 的输出格式：

- 带 `alt=sse` 时使用 SSE；不带时与官方 REST 一样返回 `application/json` 的 JSON 数组，元素之间以 `\r\n,\r\n` 分隔，没有保活行
- 每个内容事件发送一个部分 `GenerateContentResponse`，包含 `responseId`、`modelVersion`、`turnToken`、该事件所在上游帧的累计 `usageMetadata` 与一个带 `content` 的 candidate Part
- 上游带结束原因的那一帧中的内容 Part（包括只带签名的空文本 Part）与 `finishReason`、可选 `finishMessage`、`groundingMetadata`、`citationMetadata` 和最终 `usageMetadata` 一起放在最后一帧
- 响应头后的错误在 SSE 中为不带 `data:` 前缀的一行 `{"error":{"code","message","status"}}`（官方 `@google/genai` 与 google-genai 按这一形状识别流内错误），在 JSON 数组中为同形元素

### Files、Transcribe 与媒体

`POST /v1/files` 接受 multipart `file`、可选的 `purpose` 与 `expires_after[anchor]`、`expires_after[seconds]`，各段可以按任意顺序到达，同名字段以先出现的为准：

- 文件上限 512 MiB，请求额外允许 1 MiB multipart overhead；普通 scalar part 上限 64 KiB
- filename 与非空 file 必需；`purpose` 省略或为空时为 `user_data`
- `expires_after[anchor]` 只接受 `created_at`，`expires_after[seconds]` 为 3600–2592000 的整数，文件在上传后经过该秒数到期；两个字段无效时返回 400 `invalid_request_error`，文件不保存
- 省略 `expires_after` 时 `purpose` 为 `batch` 的文件 30 天后到期，其余文件长期保留；到期的文件由到期资源回收删除（见“账户持久状态”节）
- 扩展字段 `share` 为 `true` 或 `false`，指定这个文件是否分享；省略时按设置 `FILE_SHARING_UPLOADS`。`/upload/v1beta/files` 以查询参数 `share` 指定（可续传上传写在开始请求上）
- 分享时，服务在 Drive 上传完成后以 Drive API `POST /drive/v3/files/{id}/permissions`（`{"role":"reader","type":"anyone"}`）把文件设为知道链接的任何人可查看，再登记文件；分享失败时删除已上传的文件并返回 Drive 的错误；`FILE_SHARING=false` 时 `share=true` 返回 400，`/upload/v1beta/files` 在开始上传之前返回
- 分享过的文件在 OpenAI 与 Anthropic 文件对象中带扩展字段 `drive_link`，Gemini File 资源带 `driveLink`，值为 `https://drive.google.com/file/d/<Drive 文件 ID>/preview`
- 自动选号的上传跳过已知没有 Drive 授权或 Drive 空间已满的账户，已授权 Drive 的账户在前；账户在读取文件内容之前因缺少 Drive 授权或空间已满被拒时记下这一状态并换下一个账户

MIME 识别：Content-Type 为空、无效、不含子类型或为 `application/octet-stream` 时，优先按图片魔数与文件前缀检测不带参数的 MIME，Ogg 前缀记为 `audio/ogg`，WAV 前缀记为 `audio/wav`；前缀无法识别时依次按 FLAC 头、MPEG 音频帧头与扩展名（图片扩展名与音频扩展名 `aac`、`aif`、`aiff`、`flac`、`l16`、`m4a`、`mp3`、`mp4`、`mpeg`、`mpg`、`mpga`、`oga`、`ogg`、`opus`、`pcm`、`wav`、`webm`，其余扩展名查系统 MIME 表）确定。

`/v1/files` 与 `/upload/v1beta/files` 收到的 GIF 提取首帧，保持逻辑画布原尺寸画在白底上，编码为质量 92 的 JPEG 后保存，文件名不变，MIME 为 `image/jpeg`。

File object：

```json
{
  "id": "file_...",
  "object": "file",
  "bytes": 1234,
  "created_at": 0,
  "expires_at": null,
  "filename": "document.pdf",
  "purpose": "assistants",
  "status": "processed"
}
```

`expires_at` 为到期时间的 Unix 秒数，不到期时为 null。`POST /v1/files` 与 `GET /v1/files/{id}` 返回该对象。`GET /v1/files/{id}/content` 返回原始 body，并设置 `Content-Type`、attachment `Content-Disposition` 和已知时的 `Content-Length`。`DELETE /v1/files/{id}` 返回：

```json
{"id":"file_...","object":"file","deleted":true}
```

未知文件返回 404 `file_not_found`，超过大小限制返回 413 `file_too_large`。Drive 账户绑定与跨账户复制见“Drive 上传与文件 Part”节。

`GET /v1/files` 按创建时间从新到旧返回 `{"object":"list","data":[File object],"first_id","last_id","has_more"}`。`order` 为 `asc` 或 `desc`（默认），`after` 为上一页最后一个文件 ID，`limit` 为 1–10000、默认 10000，`purpose` 只返回该用途的文件。未知的 `after` 返回空页；`limit` 越界或 `order` 无效返回 400。

请求带 `anthropic-version`，或 `anthropic-beta` 含 `files-api-` 时，同一组路径按 Anthropic Files API 返回：

- 文件对象为 `{"id","type":"file","filename","mime_type","size_bytes","created_at":"<RFC 3339>","downloadable":true}`
- 上传只需 `file` 段，用途记为 `user_data`
- 删除返回 `{"id","type":"file_deleted"}`
- 错误为 Anthropic 错误对象，未知文件为 404 `not_found_error`
- 列表按创建时间从新到旧返回 `{"data","next_page","first_id","last_id","has_more"}`：`limit` 为 1–1000、默认 20；`page` 取上一页的 `next_page`（形如 `page_<文件 ID>`），也接受 `after_id` 与 `before_id`；`ids`（也接受 `ids[]` 或逗号分隔）只返回列出的文件且不分页；带 `scope_id` 时返回空列表
- 文件 ID 与 OpenAI 文件相同，可用于 Messages 的 `{"type":"file","file_id"}` source

`POST /upload/v1beta/files` 按 `X-Goog-Upload-Protocol` 或 `uploadType` 接受 `resumable` 与 `multipart`。

可续传上传：

1. 发送 `X-Goog-Upload-Command: start`，请求体为可选的 `{file:{name?,displayName?,mimeType?}}`（接受 `display_name` 与单引号字符串），`X-Goog-Upload-Header-Content-Type` 声明类型；响应头 `X-Goog-Upload-URL` 给出上传地址
2. 分块以 `X-Goog-Upload-Command: upload` 或 `upload, finalize` 与 `X-Goog-Upload-Offset` 发往该地址，偏移与已接收字节数不符时返回 400
3. `query` 返回 `X-Goog-Upload-Size-Received`，`cancel` 结束上传；地址闲置 1 小时后失效

multipart 请求体由可省略的 JSON 元数据段与文件段组成，`multipart/related` 与 `multipart/form-data` 均可。

- 显示名依次取 `displayName`、文件段的 filename 与 `X-Goog-Upload-File-Name`，均缺失时为 `file`
- 类型依次取文件段 `Content-Type`、`X-Goog-Upload-Header-Content-Type`、`mimeType`，均缺失或为 `application/octet-stream` 时按内容识别
- 完成时返回 `{file:File}` 与 `X-Goog-Upload-Status: final`

File 为 `{name:"files/<id>",displayName,mimeType,sizeBytes,createTime,updateTime,expirationTime,uri,state:"ACTIVE",source:"UPLOADED",sha256Hash?,videoMetadata?}`：

- `expirationTime` 为 `createTime` 之后 48 小时，到期的文件由到期资源回收删除
- `uri` 为 `https://generativelanguage.googleapis.com/v1beta/files/<id>`，可直接用作 `fileData.fileUri` 与 Interactions 媒体内容的 `uri`
- `sha256Hash` 为上传时计算的文件内容 SHA-256 的 Base64
- MP4 与 QuickTime 视频带 `videoMetadata:{videoDuration}`，例如 `"4s"`

`GET /v1beta/files/{id}` 返回 File，`DELETE /v1beta/files/{id}` 返回 `{}`，未知文件返回 404 `NOT_FOUND`。`GET /v1beta/files` 按创建时间从新到旧返回 `{files,nextPageToken?}`，`pageSize` 默认 10、最大 100，`pageToken` 取上一页的 `nextPageToken`。Gemini 文件与 `/v1/files` 共用存储、512 MiB 上限与 Drive 账户绑定。

元数据的 `file.name` 指定文件 ID，形如 `files/<id>`，`<id>` 为 1–40 个小写字母、数字或 `-`，首尾不能为 `-`；格式无效返回 `400 INVALID_ARGUMENT`。ID 已属于另一个文件时，multipart 上传与可续传上传的完成请求返回 `409 ALREADY_EXISTS`，消息为 `<id> already exists.`，可续传上传的开始请求照常返回上传地址。未指定时由服务分配 ID，分配的 ID 长于 40 个字符。指定的 ID 用于读取、下载、删除与 `fileData.fileUri`。

`POST /v1/audio/transcriptions` multipart 字段：

| 字段 | 取值与处理 |
| --- | --- |
| `file` | 必需非空；`audio/*`、`video/mp4`、`video/webm`；最大 512 MiB；分段 Content-Type 按 `POST /v1/files` 的规则识别；`video/webm` 改以 `audio/webm` 发送上游 |
| `model` | 默认为目录中第一个以 `generateContent` 转录的模型；接受可选 `models/` 前缀 |
| `response_format` | `json`、`text`、`srt`、`verbose_json`、`vtt`、`diarized_json`；默认 `json` |
| `language`、`languages[]` | 语言码（可重复文本字段或 JSON string array）；`detect` 与 `auto` 过滤为空自动检测 |
| `temperature` | `0..2` |
| `custom_vocabulary`、`custom_vocabulary[]`、`keywords`、`keywords[]` | 自定义词表，可重复文本字段或 JSON string array，可与词级时间戳和说话人同时启用 |
| `source_text` | SMART 模式下供语音改写或删除的原文；未显式指定 `smart_transcription` 时自动开启 SMART 模式 |
| `word_timestamps`、`speaker_labels`、`smart_transcription` | `true` 或 `false` |
| `timestamp_granularities[]` | `word` 或 `segment`，可重复；其他取值返回 `400 invalid_request` |
| `stream` | `true` 时以 SSE 返回 |
| `prompt`、`chunking_strategy` | 当前 wire 无对应字段，接受并忽略 |

`smart_transcription=true` 与显式 true 的 word timestamps 或 speaker labels 互斥，冲突组合返回 `400 invalid_request`。每次账户尝试优先上传为临时 Drive file，生成结束、失败或取消后在同账户删除；临时文件的绑定不带 purpose，不出现在文件接口中，带自上传起 48 小时的 `expires_at`，服务在请求进行中退出时由到期资源回收删除。账户缺少 Google Drive 授权或 Drive 空间已满时与内联媒体路径一致：200 MiB 以内在当前账户直接以 `inlineData` 发送；超过 200 MiB 的文件只调度到 Drive 可用的账户，没有这样的账户时返回需要 Drive 的错误。多说话人相邻转录分段拼接按官网规则补空格。

各 `response_format` 的输出：

- `text` 格式返回 `text/plain; charset=utf-8`
- `srt` 与 `vtt` 按 `segments` 每段生成一条字幕，分别返回 `text/plain; charset=utf-8` 与 `text/vtt; charset=utf-8`
- `srt`、`vtt`、`verbose_json` 与 `diarized_json` 在未设置 `word_timestamps` 且 `smart_transcription` 不为 `true` 时请求词级时间戳
- `diarized_json` 在未设置 `speaker_labels` 且 `smart_transcription` 不为 `true` 时请求说话人
- `json` 返回 `{"text","usage"?}`，`usage` 为 `{"type":"tokens","input_tokens","output_tokens","total_tokens","input_token_details"?:{"audio_tokens","text_tokens"}}`，上游没有用量时省略

`verbose_json`：

```json
{
  "task": "transcribe",
  "language": "en",
  "duration": 1.25,
  "text": "Hello",
  "segments": [{"id":0,"seek":0,"start":0,"end":1.25,"text":"Hello","tokens":[],"temperature":0,"avg_logprob":0,"compression_ratio":0,"no_speech_prob":0,"speaker":"Speaker 1"}],
  "words": [{"word":"Hello","start":0,"end":1.25,"speaker":"Speaker 1"}],
  "usage": {"type":"duration","seconds":1.25}
}
```

- `language` 是规范化后的请求语言；`detect` / `auto` 或未传时省略
- `segments` 来自 response Part field 23，`speaker` 在上游给出说话人时出现
- `words` 只在 `timestamp_granularities[]` 含 `word` 或 `word_timestamps=true` 时返回，单词数与 timestamp span 数一致时生成
- `duration` 对 WAV 输入取文件头的时长，其他格式取最后一个词的结束时间与上游 `AUDIO` 输入 token 数除以 25 两者中的较大值
- `diarized_json` 为 `{"task","duration","text","segments":[{"type":"transcript.text.segment","id":"seg_0","start","end","text","speaker"}],"usage"?}`，`usage` 与 `json` 相同

`stream=true` 时，上游每段转录正文写出一个 `{"type":"transcript.text.delta","delta"}` 事件；`diarized_json` 改为每个分段写出一个 `transcript.text.segment` 对象；结束时写出 `{"type":"transcript.text.done","text","usage"?}`。事件流开始前出错按非流式返回错误，开始后出错写出 `{"error":{...}}` 数据帧。流式开始输出后不再切换账户重试。

`POST /v1/audio/translations` 接受 `file`、`model`、`prompt`、`response_format`（`json`、`text`、`srt`、`verbose_json`、`vtt`，默认 `json`）与 `temperature`（0–2）。服务先按转录规则转录音频，再用文本模型把转录译为英文：

| `model` | 转录模型 | 翻译模型 |
| --- | --- | --- |
| 省略或转录模型 | `model`（省略时为默认转录模型） | `gemini-flash-latest` |
| 其他模型 | 默认转录模型 | `model` |

- `srt`、`vtt` 与 `verbose_json` 请求词级时间戳并逐段翻译，保留每段起止时间；`json` 与 `text` 整段翻译
- 翻译请求用 JSON Schema 要求输出与分段数相同的字符串数组；`prompt` 作为译文的上下文与风格说明，`temperature` 作用于翻译
- `json` 返回 `{"text"}`；`verbose_json` 返回 `{"task":"translate","language":"english","duration","text","segments","usage":{"type":"duration","seconds"}}`，没有 `words`
- 转录为空时跳过翻译；译文段数与转录不一致时返回 502 `upstream_error`

`POST /v1/images/generations`：

| 字段 | 取值与处理 |
| --- | --- |
| `model` | 省略时取公开目录顺序中支持 `generateContent` 的首个 `image_route` 模型 |
| `prompt` | 必需 |
| `n` | 默认 `1`，范围 1–10 |
| `size` | `auto` 或 `WIDTHxHEIGHT`，为输出图片尺寸 |
| `quality` | `auto`、`low/standard=1K`、`medium/hd=2K`、`high/xhigh/max=4K` |
| `background` | `auto`、`opaque` 或 `transparent`，只对支持指定背景的模型发送；`transparent` 的输出用 `png` 或 `webp` 才带透明通道 |
| `output_format` | `png`（默认）、`jpeg`（也接受 `jpg`）、`webp`、`gif`（多帧动图，仅返回单张图时输出单帧 GIF）或 `svg`（`svg` 触发 `svg_layering` 并直接返回分层 SVG） |
| `output_compression` | 0–100，默认 100，为 JPEG 与 WebP 的编码质量 |
| `frame_count`、`frame_duration_ms` | 仅用于 `output_format: "gif"`：`frame_count` 范围 2–16（默认 9），`frame_duration_ms` 为正整数毫秒（默认 200，按 10 ms 取整，上限 655350 ms）；未指定 `size` 与 `quality` 时默认取 `1K`；引导支持多图输出的模型单次生成连续帧并合成为循环 GIF，返回帧数少于请求数时写入服务日志与请求记录 |
| `complexity` | 映射推理强度（`low`/`medium`/`high` 等） |
| `response_format` | `url` 返回 data URL；省略或其他值返回 Base64 `b64_json` |
| `stream` | boolean |
| `safety_identifier`、`user` | 响应回传 `safety_identifier`，为空时回传 `user` |
| `moderation`、`style`、`partial_images`、`svg` | 没有上游对应项，不影响请求 |

- 每张图片单独生成，按序合并到 `data`；有图片失败时的处理与[一次生成多个回答](#7-公开端点状态映射与实现)相同
- `size` 对支持自定义像素尺寸的模型在宽高均为 64 倍数（256–4096）且未被更高 `quality` 覆盖时直传 `WIDTHxHEIGHT`；其余情况取模型 `image_aspect_ratios` 中比值最接近的宽高比，目录未列出时在 1:1、2:3、3:2、3:4、4:3、4:5、5:4、9:16、16:9、21:9 中选择，分辨率取 `image_output_resolutions` 中能覆盖 `size` 的最小一档（按与 `size` 等面积的正方形边长比较，512、1K、2K、4K 依次为 512、1024、2048、4096），超过全部档位时取最大一档
- 模型列出 `image_output_resolutions` 时，`quality` 取其中最接近的分辨率；它高于 `size` 对应的分辨率时按 `quality` 生成
- 请求指定宽高比、分辨率与背景，与官网运行设置的 Aspect ratio、Resolution 与 Background 相同；`size` 与 `quality` 都省略时使用模型目录给出的默认分辨率，`output_format` 为 `gif` 时默认取 `1K`
- 生成的图片从中央取与 `size` 同宽高比的最大区域，缩放为 `size`；生成的图片任一边小于 `size`、或 `size` 为 `auto` 与省略时保持生成尺寸；不需要缩放、`output_format` 为 `jpeg` 且 `output_compression` 为 100 时原样返回上游图片
- 输出按 `output_format` 编码：PNG 为 8 位 RGB（带透明通道时为 RGBA），WebP 为质量取 `output_compression` 的有损编码，GIF 在模型单次返回多张图片时按 `frame_duration_ms` 合成为循环 GIF89a 动图、返回单张图片时输出单帧 GIF
- `stream:true` 时以 SSE 返回，每张图片完成后立即发送一个 `image_generation.completed` 事件，有图片失败时最后发送错误事件

响应为 `{"created":<UNIX>,"background","data":[{"b64_json":"...","revised_prompt":"..."}],"output_format","quality","size","usage","safety_identifier"?}`，`response_format` 为 `url` 时 `data` 项为 `{"url":"data:<MIME>;base64,...","revised_prompt":"..."}`：

- `size` 为输出图片的实际宽高
- `background` 为输出图片的实际背景：上游返回带透明通道的图片且 `output_format` 不是 `jpeg` 时为 `transparent`，其余为 `opaque`
- `quality` 为请求的 `low`、`medium`、`high`、`xhigh` 或 `max`，其余按生成分辨率记为 `low`（512、1K）、`medium`（2K）或 `high`（4K、8K），请求没有指定分辨率时按输出图片的像素数判断
- `usage` 为各张图片上游用量的合计 `{input_tokens,input_tokens_details:{text_tokens,image_tokens},output_tokens,output_tokens_details:{text_tokens,image_tokens},total_tokens}`，文本与图片 token 分别取上游按模态细分的 `TEXT` 与 `IMAGE` 项，上游没有给出该模态时为 0
- `revised_prompt` 只在上游同时返回文本时出现

错误：任一张未返回最终图片时返回 HTTP 502 `upstream_error`，结束原因不是正常结束时写入错误消息，例如 `image_recitation`；其他生成错误按该错误返回，整个请求只返回错误。

流式事件为 `{"type":"image_generation.completed","b64_json","usage","background","created_at","output_format","quality","safety_identifier"?,"size"}`：

- `size` 为该张图片的实际宽高，`usage` 为该张图片的上游用量
- 事件按图片完成的先后发送，只有完成事件，没有 partial image 事件
- 第一张图片发送前生成失败时按非流式返回错误，之后失败时写出 `{"error":{...}}` 数据帧

`POST /v1/images/edits` 接受 multipart 的 `image` 或 `image[]`（一个或多个文件）、`prompt`、`mask`，以及与图片生成相同的 `model`、`n`、`size`、`quality`、`background`、`output_format`、`output_compression`、`frame_count`、`frame_duration_ms`、`complexity`、`response_format`、`stream`、`safety_identifier`、`user`；响应格式也相同，流式事件类型为 `image_edit.completed`。

- 输入图片按顺序作为参考图写在提示词之前；二进制图片优先按文件头魔数识别并规范 MIME 别名，GIF 取首帧、保持原尺寸画在白底上并编码为质量 92 的 JPEG，BMP、TIFF、ICO、TGA、PNM、PSD/PSB、AVIF、JPEG XL 与 JPEG 2000 自动转为 PNG，相机原始格式（DNG、CR2、CR3、NEF、ARW、RAF、RW2、ORF、PEF、SRW）提取内嵌 JPEG 预览图后发送上游
- `mask` 支持上述全部本地解码的图片格式（含 PNG、JPEG、WebP、GIF、BMP、TIFF、ICO、TGA、PNM、PSD/PSB、AVIF、JPEG XL、JPEG 2000 与相机原始格式），将完全透明的像素转为白色、其余为黑色生成 PNG 遮罩，放在输入图片之后，并附说明“白色为编辑区域、黑色保持不变”
- `input_fidelity`、`partial_images` 没有上游对应项，不影响请求
- 缺少图片或提示词、遮罩无法解码时返回 400

`POST /v1/audio/speech`：

| 字段 | 取值与处理 |
| --- | --- |
| `model`、`input` | 必需 |
| `voice` | 音色名，或自定义声音对象 `{"id":"voice_..."}`；省略时为模型目录的默认音色 |
| `response_format` | 默认 `mp3`；支持 `mp3`、`opus`、`aac`、`flac`、`wav`、`pcm` |
| `speed` | `0.25..4.0` |
| `instructions` | 文本 part 的 `speechMetadata.style` |
| `temperature` | 可选，`0..2`，省略时为模型默认值 |
| `stream_format` | `audio`（默认）返回音频文件；`sse` 以 SSE 返回；其他取值返回 `400 invalid_request` |

- `speed` 省略、`0` 或 `1` 为正常语速，其他值以 `Speak at <speed> times the normal speaking rate.` 追加到语音风格
- 旧 TTS 模型的提示为 `instructions + "\n\n## Transcript:\n" + input`，`input` 已带该标题时不再添加

`mp3`、`opus`、`aac` 与 `pcm` 在生成过程中边编码边返回，客户端收到第一段即可播放；`wav` 与 `flac` 的文件头含总长度，生成结束后整段返回。已返回一部分后生成出错时连接中断，不会正常结束。

`stream_format:"sse"` 时：

- 每段音频写出一个 `{"type":"speech.audio.delta","audio":"<Base64>"}`，各段 `audio` 可直接拼接后解码
- `pcm` 每段都是完整的采样，`wav` 与 `flac` 只有一段
- 最后写出 `{"type":"speech.audio.done","usage":{"input_tokens","output_tokens","total_tokens"}}`
- 生成出错时写出 `{"error":{...}}` 数据帧

上游返回 MP3（Lyria 等）时先解码为 PCM，`mp3` 原样返回上游数据。`pcm` 返回 PCM body 与采样参数；上游返回 PCM16 WAV 时先提取音频数据。`wav` 将 PCM 按有效 rate 与 channels 封装为 16-bit WAV；原生 WAV 保留对应音频格式，多个片段先合并 PCM 数据再封装。

各格式的编码：

| 格式 | 编码 | MIME | 采样率 |
| --- | --- | --- | --- |
| `mp3` | MPEG-1 Layer III 192 kbit/s CBR | `audio/mpeg` | 32/44.1/48 kHz |
| `opus` | Ogg Opus | `audio/opus` | |
| `aac` | ADTS AAC-LC | `audio/aac` | 44.1/48 kHz |
| `flac` | 16-bit FLAC | `audio/flac` | |

响应设置 `Content-Type`，整段返回时另设 `Content-Length`。

旧 TTS 模型的语音请求按官网 wire 在台词前写入 `## Transcript:\n`，AUDIO-only generation config 不写默认 `maxOutputTokens`；`responseModalities` 与 `speechConfig` 分别写入官网 wire 的对应槽位。

### Imagen

Gemini `POST /v1beta/models/{model}:predict` 以 Imagen 模型生成图片，`{model}` 为实时目录中带 `predict` 方法的模型：

```json
{
  "instances": [{"prompt": "a red apple"}],
  "parameters": {"sampleCount": 1, "aspectRatio": "1:1", "negativePrompt": "blur", "imageSize": "2K", "includeRaiReason": true}
}
```

| 字段 | 取值与处理 |
| --- | --- |
| `instances` | 一个或多个实例，`prompt` 为提示词；每个实例按同一组参数依次生成一次 |
| `sampleCount` | 图片数 |
| `aspectRatio` | 宽高比 |
| `negativePrompt` | 反向提示词 |
| `imageSize` | 输出分辨率 |
| `includeRaiReason` | 为 true 时返回被拦下图片的原因 |

响应 `predictions[]` 按 `instances` 顺序排列，每项为 `bytesBase64Encoded` 与 `mimeType`；某个实例生成出错时返回该错误。被安全策略拦下的图片在 `includeRaiReason` 为 true 时以 `{"raiFilteredReason": "<上游给出的原因>"}` 列出，否则省略；全部图片被拦下时响应为 `{}`。模型不在实时目录或没有 `predict` 方法时返回 404 `NOT_FOUND`，上游错误按 Gemini 错误体返回。

### Decisions

`POST /v1beta/decisions` 以实时目录中带 `createDecision` 方法的模型回答决策问题，请求与响应同官方 Decisions API。官网前端尚未调用这类模型：Playground 只列出示例应用，示例应用经 Gemini API 以付费 API key 调用，本服务经网页的 `CreateDecision` 发送，每次请求在运行日志记一条 `WARN`（`Decision 请求 | 模型=<模型> | 官网前端尚未调用该模型`）：

| 字段 | 取值与处理 |
| --- | --- |
| `model` | 模型 ID，可带 `models/` 前缀 |
| `input` | 字符串、单个内容块或内容块数组，内容块的处理见下表 |
| `questions` | 问题 ID 到问题的映射，按 ID 排序发送 |
| `type` | `noul`、`choice` 或 `score` |
| `instructions` | 字符串、`text` 内容块或其数组 |
| `criteria` | noul 为可选的 `true_description` 与 `false_description`；choice 为选项 ID 到说明，按 ID 排序发送；score 为从低到高的等级说明 |

| 内容块与字段 | 处理 |
| --- | --- |
| `text` | 照发 |
| 媒体 `data` | 照发 |
| HTTPS `uri` | 照发 |
| 本服务 Files API 的 `uri` | 下载后内联发送 |
| YouTube `uri` | 照发 |
| `audio/webm` | 以 Opus 枚举发送 |
| `resolution` | 照发 |
| 视频与文档的 `ultra_high` | 上游返回 400 |
| `processing` 的页码、选区、截取与 `agentic` | 与原生 Interaction 模型的附件相同，见 [Gemini GenerateContent](#gemini-generatecontent) |
| `processing` 的 `static`、`auto` | 不发送 |
| `function_call`、`function_result` | 写成 JSON 文本 |
| `thought` | 不发送 |

- 图片、音频、视频、PDF、文本与 Office 文档之外的类型返回 400
- Decision 模型只有 `createDecision` 方法，`generateContent`、`countTokens`、Chat 与 Interactions 请求返回官方原文的 404
- 回答按问题 ID 返回，字段依次为 `type`、`noul`/`choice`/`score`、`legend`、`probabilities` 与 `confidence`；choice 的 `probabilities` 按概率从高到低，score 的 `probabilities` 与 `legend` 按等级序号
- `usage` 为 `total_input_tokens`、`input_tokens_by_modality`、`total_output_tokens`（始终为 0）与 `total_tokens`
- 输入被上游拦截时与官方一样返回 400，错误体为 `{"error":{"code":"<类别>","message":"<上游说明>"}}`，类别为 `safety`、`prohibited_content`、`blocklist`、`image_safety`，其余原因为 `content_blocked`
- 其他上游错误按 Gemini 错误体返回

### Lyria 4

`lyria-4` 经 `CreateInteractionStream` 生成音乐，各入口的字段处理：

| 入口与字段 | 处理 |
| --- | --- |
| 文本提示词 | 照发 |
| 音频参考 | 上传 Drive 后引用，账户没有可用的 Drive 时内联 |
| 图片、视频与 PDF 输入 | 上游返回 400 |
| 系统指令 | 写在首个用户轮开头 |
| 输出模态含 `TEXT` | 只发 `AUDIO` |
| `seed` | 照发 |
| 温度、topP、输出上限 | 不发送 |
| 思考设置与工具 | 不发送 |
| 模型轮的音频与思考签名 | 签名步骤加内联音频 |
| `countTokens` | 照发 |
| Gemini 输出 | 文本加 MP3 |
| Gemini `responseFormat.audio` | 转码 |
| Interactions 省略 `response_format` | MP3 原样返回 |
| Interactions `response_format` 音频 | 转码 |
| Interactions `previous_interaction_id` | 重建前序内容 |
| Chat、Anthropic 输出 | 正文加媒体链接 |
| Chat `audio.format` | 转码为 `message.audio` |
| Responses 输出 | `output_text` 中的媒体链接 |
| `/v1/audio/speech` | 按 `response_format` 编码 |

- 系统指令包括 Gemini `systemInstruction`、Interactions `system_instruction`、Chat 与 Anthropic 的 system、Responses `instructions`；上游对 interaction 索引 6 返回 `Developer instruction is not enabled for this model`
- 流式请求在音频生成完后一次输出音频

### Video

OpenAI `POST /v1/videos` 接受 JSON 或 multipart：

| 字段 | 取值与处理 |
| --- | --- |
| `model` | 省略时取公开目录顺序中首个视频模型（`generateContent` 模型列出 `video_output_resolutions`） |
| `prompt` | 有 `input_reference` 时可以为空，否则必需 |
| `seconds` | 秒数或数字字符串，可以带小数；默认 4；按模型选项取最接近值，响应的 `seconds` 为实际发送的时长 |
| `size` | `1280x720`、`720x1280`（默认）、`1792x1024`、`1920x1080`、`1024x1792`、`1080x1920` |
| `input_reference` | JSON 中为 file ID/data URL；multipart 中为文件 |

- `input_reference` 文件段的 Content-Type 缺失、无效或为 `application/octet-stream` 时按内容识别图片类型

OpenAI video object：

```json
{
  "id": "operation-id",
  "object": "video",
  "model": "gemini-omni-1.1-flash",
  "status": "queued",
  "progress": 0,
  "created_at": 0,
  "size": "720x1280",
  "seconds": "4",
  "prompt": "lake at dawn",
  "completed_at": null,
  "expires_at": null,
  "error": null,
  "remixed_from_video_id": null
}
```

video object 字段：

- `prompt` 为创建任务时的提示词
- `completed_at` 为结果视频登记时的 Unix 秒数，未完成时为 null
- `expires_at` 为 `completed_at` 之后 48 小时的 Unix 秒数，未完成时为 null；到期的结果视频与任务由到期资源回收删除（见“账户持久状态”节）
- `remixed_from_video_id` 为 null；`error` 在失败时为错误对象，其余为 null

`GET /v1/videos/{id}` 返回当前对象：

- 完成时 status 为 `completed`、progress 为 `100`
- 服务重启前没有生成完成的任务按本地记录返回 status 为 `failed`、progress 为 `100` 的对象，并带 `error:{"code":"video_not_found","message":"服务重启前任务没有生成完成"}`

`GET /v1/videos/{id}/content` 接受省略或 `variant=video`：未完成时返回 409 `video_not_ready`，结果视频已从 Drive 删除时返回 404 `video_not_found`；成功下载设置媒体 `Content-Type`、`attachment; filename="video.mp4"` 和已知的 `Content-Length`。

`GET /v1/videos` 从资源绑定列出视频，按创建时间从新到旧返回 `{"object":"list","data":[video object],"first_id","last_id","has_more"}`：

- `order` 为 `asc` 或 `desc`（默认），`after` 为上一页最后一个视频 ID，`limit` 为 0–100、默认 20
- 页内每个视频给出与 `GET /v1/videos/{id}` 相同的对象；读取任务状态失败时返回该错误

`DELETE /v1/videos/{id}` 先读取任务状态：

- 已完成的删除 Drive 结果文件，并解除结果文件与任务的绑定；失败的只解除任务绑定；两者都返回 `{"id","object":"video.deleted","deleted":true}`
- 未结束的任务返回 409 `video_not_ready`

未知或已删除的视频在查询、下载与删除时都返回 404 `video_not_found`。

视频创建成功后按 operation ID 写入以下资源绑定：

```json
{
  "kind": "video-operation",
  "created_at": "2026-01-01T00:00:00Z",
  "video": {
    "model": "gemini-omni-1.1-flash",
    "seconds": "4",
    "size": "720x1280",
    "prompt": "lake at dawn",
    "completed_at": 1767225900
  }
}
```

`model`、实际发送的 `seconds`、`size`、`prompt`、结果视频登记时间 `completed_at` 与 UTC `created_at` 随创建账户持久保存，后续查询从资源绑定恢复；生成服务或进程重新启动后，OpenAI POST 与 GET 仍返回相同字段。

`size` 为宽高比与分辨率换成模型支持的值后实际生成的尺寸：360p 为 `640x360` 或 `360x640`，720p 为 `1280x720` 或 `720x1280`，1080p 为 `1920x1080` 或 `1080x1920`，4k 为 `3840x2160` 或 `2160x3840`。公开对象的 `created_at` 是绑定创建时间的 Unix 秒。

Gemini `:predictLongRunning` 请求：

```json
{
  "instances": [{
    "prompt": "...",
    "image": {
      "inlineData": {"mimeType":"image/jpeg","data":"..."}
    }
  }],
  "parameters": {
    "numberOfVideos": 1,
    "sampleCount": 1,
    "aspectRatio": "16:9",
    "durationSeconds": 4,
    "resolution": "720p"
  }
}
```

请求字段：

- `instances` 有一个或多个，每个实例至少有非空 prompt、image、lastFrame 或 referenceImages 之一；image 必须在 `inlineData` 与 `fileData:{mimeType,fileUri}` 中选择一个
- `numberOfVideos` 为 0 时读取 `sampleCount`，两者均为 0 时默认 1，范围 1–4，为每个实例各生成这些视频；每个视频创建一个任务
- `durationSeconds` 接受数字或数字字符串，可以带小数

duration、aspect ratio 与 resolution 的取值：

- 省略时分别为 `4`、`16:9`、`720p`
- 换成实时模型 `video_durations_seconds`、`video_aspect_ratios`、`video_output_resolutions` 中最接近的取值：时长按秒数、宽高比按比值对数、分辨率按像素高度，距离相同时取较大值
- 负数时长返回 400；模型列出对应选项时，无法解析的宽高比与分辨率返回 400，未列出时原样发送

创建与查询：

- 创建返回 `{"name":"operations/<ID>"}`，多个视频时 `<ID>` 为各任务 ID 按实例顺序以 `~` 连接
- 中途创建失败时停止，已创建的任务照常返回；第一个即失败时返回该错误
- Gemini operation 使用同一份持久元数据恢复创建账户；Gemini 响应只包含 `name`、`done` 与完成后的 `response.generateVideoResponse.generatedSamples`

`GET /v1beta/operations/{id}` 与 `GET /v1beta/models/{model}/operations/{id}`：

```json
{
  "name": "operations/<ID>",
  "done": true,
  "response": {
    "generateVideoResponse": {
      "generatedSamples": [{
        "video": {"uri":"http://<HOST>/v1beta/files/<FILE_ID>:download?alt=media","mimeType":"video/mp4"}
      }]
    }
  }
}
```

`response` 在全部任务 done 时出现，带 `"@type":"type.googleapis.com/google.ai.generativelanguage.v1beta.PredictLongRunningResponse"`，`generatedSamples` 按创建顺序列出有产物的任务，uri 为各任务结果视频的 Files API 下载地址；无产物时为空。

任务生成失败时 operation 带 `error:{code,message,status}`，`code` 为 `google.rpc.Code` 数值，例如 `RESOURCE_EXHAUSTED` 为 8；服务重启前没有生成完成的任务带 `error:{"code":5,"message":"服务重启前任务没有生成完成","status":"NOT_FOUND"}`；查询任务状态失败时返回该错误。

两个入口按模型 ID 或目录别名找到能输出视频的模型（`generateContent` 模型列出 `video_output_resolutions`，如 `gemini-omni-1.1-flash`），在可调用该模型且 Drive 可用的账户上创建 `omni-` 开头的任务 ID 并立即返回，服务在后台按 [Omni Interaction](#omni-interaction) 生成；模型不输出视频时返回 404：

- 宽高比与分辨率换成模型选项中最接近的取值，时长换成 `video_duration_range` 范围内的秒数
- 按输入核对模型目录的 `video_tasks`：有参考图时为 `reference_to_video`，只有起始图时为 `image_to_video`，没有图片时为 `text_to_video`，目录没有列出该任务时返回 400；请求带参考图或起始图任务，文字生成视频以及提示词为空、只有图片时与官网一样不带任务；图片在提示词之前，提示词为空时内容只有图片；反向提示词以 `\n\nNegative prompt: <文本>` 附加在提示词末尾；尾帧返回 400
- 内联图片与其他账户的文件引用上传到生成账户的 Drive，文件名为 `<任务 ID>-image-<序号>`，purpose 为 `assistants`，带自上传起 48 小时的 `expires_at`，生成结束后删除，服务在生成进行中退出时由到期资源回收删除；生成账户自己的文件引用直接使用
- 生成的 MP4 上传到创建账户的 Drive，以官网视频页的文件名绑定为任务结果，查询、下载、列出与删除见上文
- 扩展参数 `share` 为 `true` 或 `false`，指定结果视频是否分享，省略时按设置 `FILE_SHARING_VIDEOS`；OpenAI 写在请求 JSON 或表单字段中，Gemini 以 `predictLongRunning` 的查询参数 `share` 指定；`FILE_SHARING=false` 时 `share=true` 返回 400。分享的结果视频在上传后以与上传文件相同的 Drive 权限设为知道链接的任何人可查看，分享失败时删除该 MP4，任务以 Drive 的错误结束；完成后 OpenAI 视频对象带扩展字段 `drive_link`，Gemini operation 的 `generatedSamples[].video` 带 `driveLink`
- 请求没有指定账户时，生成账户在冷却中或上游返回 401、403、429 与 5xx 时换另一个能运行该模型的账户重新生成，图片输入重新上传到该账户，任务与结果仍属于创建账户；指定账户时以该错误结束
- 生成失败时 Gemini operation 为 `done` 并带 `error:{code,message,status}`，OpenAI 对象 status 为 `failed` 并带 `error:{"code":"video_generation_failed","message"}`
- 创建请求的响应带 `Content-Length` 与 `Connection: close`，写出后服务在本请求内等本请求创建的任务生成结束，把各任务最后一次生成的用量（含视频模态细分）相加并与失败原因一起记入这条请求记录
- 服务重启时尚未完成的任务为已结束且没有结果，说明为 `服务重启前任务没有生成完成`

### 标准 Live 端点

`GET /ws/google.ai.generativelanguage.<版本>.GenerativeService.BidiGenerateContent` 是 Gemini API 的 Live WebSocket，官方 SDK 把基础地址换成本服务即可连接；路径以 `//ws/` 开头时（JS SDK 以带尾斜杠的基础地址拼出）先去掉多出的斜杠。API key 的来源同 `/v1beta`。会话、账户选择与换号同 `/v1/live`，Live 模型由目录的 `bidiGenerateContent` 方法选账户。

客户端帧按 proto3 JSON 解码，字段名接受驼峰与下划线两种写法，每帧只有一个消息字段，首帧为 `setup`。服务端消息以 WebSocket 二进制帧发送。客户端消息：

| 消息 | 内容 |
| --- | --- |
| `setup` | 换成 `/v1/live` 的 setup，字段对应见下表 |
| `clientContent` | `turns` 的文本与 `inlineData` part 与 `turnComplete` |
| `realtimeInput` | `text`；`audio`、`video` 与 `mediaChunks` 中的 `audio/pcm`（单声道，采样率取 `rate` 参数，省略为 16 kHz，其他采样率重采样到 16 kHz）与图片（`image/jpeg` 原样发送，`image/png`、`image/webp` 转成 JPEG）；`audioStreamEnd` |
| `toolResponse` | `functionResponses` 的 `id`、`name`、`response`、`willContinue` |
| `contextUpdate` | `systemInstruction` 与 `tools` |

| setup 字段 | `/v1/live` setup |
| --- | --- |
| `model` | `model`，去掉 `models/` 前缀 |
| `generationConfig.responseModalities` | `output_modalities` |
| `generationConfig.speechConfig.voiceConfig` | `voice`，取 `prebuiltVoiceConfig.voiceName` 或 `voice` |
| `generationConfig.speechConfig.languageCode` | 对话模型为 `language_code`；与 `translationConfig` 同时出现时随目标语言发送 |
| `generationConfig.mediaResolution`、`thinkingConfig.thinkingLevel` | `media_resolution`、`thinking_level`；`thinkingConfig.includeThoughts` 为真时输出思考 part |
| `generationConfig.enableAffectiveDialog` | `enable_affective_dialog` |
| `generationConfig.translationConfig` | `translation` |
| `systemInstruction` | `system_instruction`，文本 part 以换行连接 |
| `tools` | `tools` 与 `google_search`，只含 `functionDeclarations` 与 `googleSearch` |
| `realtimeInputConfig` | `automaticActivityDetection`（含 `disabled`、起止灵敏度、`prefixPaddingMs`、`silenceDurationMs`）、`activityHandling`（`START_OF_ACTIVITY_INTERRUPTS` / `NO_INTERRUPTION`）、`turnCoverage` 与 `interimTranscriptTimestampEnabled` |
| `proactivity` | `proactive_audio`、`proactive_video` |
| `sessionResumption` | `session_resumption`（空对象启用恢复句柄）与 `sessionResumption.handle`（`session_token`） |
| `contextWindowCompression` | `context_window_compression`，`slidingWindow.targetTokens` 为 `target_tokens` |
| `inputAudioTranscription` | 输入转写；`sourceText`、`wordTimestamp`、`diarization`、`languageCodes`、`customVocabulary` 与 `mode: SMART` 对应 `transcription` |
| `outputAudioTranscription` | 请求输出转写事件 |

- AI Studio 的 Live 不提供的 `speechConfig.voiceConfig.replicatedVoiceConfig` 以参数错误结束连接，原因为 `speechConfig.voiceConfig.replicatedVoiceConfig is unsupported (presets only)`；`realtimeInput.activityStart` 与 `activityEnd` 透传为上游活动起止帧
- `gemini-live-1` 等走 `createInteractionBidiStream` 的模型按“Interactions Live 会话”节的字段表换成上游消息，表中参数错误的字段以参数错误结束连接
- 实时转录模型省略 `responseModalities` 时默认使用 `TEXT`，省略 `inputAudioTranscription` 时仍输出 `inputTranscription` 与 `interimInputTranscription`；`mediaResolution` 忽略，`sessionResumption` 与 `contextWindowCompression` 透传上游
- `systemInstruction` 只取文本 part，`clientContent.turns` 只取文本与 `inlineData` part，含其他 part 时以参数错误结束连接；`tools` 中 `functionDeclarations` 与 `googleSearch` 之外的工具同样以参数错误结束连接
- 服务端消息按 Gemini 官方字段顺序编码：
  - `setupComplete`
  - `serverContent`：`modelTurn` 的文本、请求了 `includeThoughts` 时的 `thought: true` 思考文本与 `inlineData` part、`groundingMetadata`、`inputTranscription`、`outputTranscription`、`interimInputTranscription`、`generationComplete`、`turnComplete`、`interrupted`
    - `inputTranscription` 与 `outputTranscription` 只在 setup 请求了对应转写时发送
  - `toolCall`（`functionCalls` 的 `id`、`name`、`args`）与 `toolCallCancellation`（`ids`）
  - `goAway`（可选 `timeLeft`）；上游 WebChannel 返回 `google.rpc.Code` `0`（`OK`）时按正常结束关闭，`1`（`CANCELLED`，上游到达单连接时长上限，约 2 分钟）时：走 Interactions Live 会话的模型在 setup 带 `contextWindowCompression`（`/v1/live` 为 `context_window_compression`）时，服务紧接着以已有对话的文字记录重建上游会话，客户端连接不断，新会话的 `setupComplete` 不转发，此前的画面与音频不带入新会话；对话记录含函数调用的名称与参数，客户端在重建后交回此前调用的函数结果时，内容以 `{"arguments":<调用参数>,"result":<原内容>}` 发送，因为上游接受不认识的调用 ID，但新会话的模型只能按顺序猜测结果属于哪次调用；上游丢失会话（`Unknown SID`）时在同样条件下重建，模型还没有回答的输入（含函数结果）按原顺序在新会话上重发，其中用户的文本与语音不写进对话记录，`realtimeInput` 的音频为最近 30 秒内发来的、图像为最近一张；重建期间客户端发来的输入按顺序在新会话上发送，手动语音检测的 `activityStart` 在新会话上恢复；重建失败时以写明上游原因的错误关闭；其余情况发出 `timeLeft: "0s"` 的 `goAway` 后以 1000 正常关闭
  - 请求了 `sessionResumption` 时的 `sessionResumptionUpdate`（`newHandle`、`resumable`）
- 会话结束与出错都以 WebSocket 关闭帧表示，关闭码与官方 Live API 一致，原因为英文错误文本，超过 123 字节时保留放得下的完整句子：

| 结束原因 | 关闭码 |
| --- | ---: |
| 正常结束 | 1000 |
| 请求无效，含模型不支持的设置（HTTP 400 类） | 1007 |
| 认证、权限，模型不存在或没有 `bidiGenerateContent` 方法（HTTP 401、403、404 类） | 1008 |
| 其他错误 | 1011 |

### Live Interactions

`gemini-live-1`、`gemini-live-duplex-1` 等走 `createInteractionBidiStream` 的模型另有 Gemini API 的 Live Interactions 入口，`/v1` 与 `/v1beta` 都可用：

| 端点 | 内容 |
| --- | --- |
| `POST /v1beta/interactions` | 模型为这类模型时保存会话配置并返回 `{id, object, model, status, created}`，连接 WebSocket 时才打开上游会话；须 `store: false` |
| `POST /v1beta/interactions/{id}/auth_tokens` | 签发绑定该会话的临时令牌 `auth_tokens/<64 位十六进制>`，`expire_time` 缺省为 30 分钟、最长 20 小时；返回 `{auth_token, expires_at}` |
| `DELETE /v1beta/interactions/{id}/auth_tokens/{token}` | 撤销令牌 |
| `GET /v1beta/interactions/live` | WebSocket；以 API key 或 `auth_token` 查询参数鉴权，令牌只能连接它绑定的会话 |
| `POST /v1beta/interactions/{id}:webrtc` | 501：上游是网页的 WebChannel，没有 RTP 媒体通道 |

会话配置取 `model`、`system_instruction`、`tools`（`function` 与 `google_search`）、`input`（`input_mode: "silent"`，文本）与 `generation_config` 的 `thinking_level`、`speech_config`（对象、一项数组或 `speakers` 的 `voice` 与 `language`）、`audio_config`（`input_stream` 为 `audio/pcm;rate=<N>`，缺省 16 kHz，其他采样率重采样到 16 kHz；`vad_mode`；`activity_handling`）、`proactivity_config`、`transcription_config`、`tool_choice`（`"auto"`；`"none"` 时不声明工具）与采样参数，按“Interactions Live 会话”节的字段表换成 setup；`previous_interaction_id`、`store` 不为 `false`、`video_config`、`image_config` 与该表中参数错误的字段返回参数错误。

WebSocket 首个客户端事件为 `interaction.connect`（`id`）或 `interaction.create`（会话配置同上）。客户端事件：

| 事件 | 会话消息 |
| --- | --- |
| `input` | `content` 的文本与内联媒体合成一个 user 轮 |
| `input.audio.append` | 实时音频 |
| `input.video.append` | 实时图像，PNG 与 WebP 转成 JPEG |
| `input.audio.stop` | 不发送 |
| `input.audio.activity_start`、`input.audio.activity_end` | `vad_mode: "manual"` 的服务转发；自动语音检测时以 `error` 事件结束连接 |
| `function_result` | 函数响应，`is_error` 为真时响应为 `{"error": result}` |
| `interaction.update` | 以 `system_instruction`、`tools` 重建会话；以 `auth_token` 连接时返回 `PERMISSION_DENIED` 的 `error` 事件，连接保持 |
| `interaction.complete`、`interaction.cancel`、`interaction.disconnect` | 结束上游会话，前两者先发送 `interaction.completed`、`interaction.cancelled` |

断开后重新连接同一会话时，此前的对话按“Interactions Live 会话”节的重建会话写进新会话。

服务端事件：setup complete 为 `interaction.connected`（`interaction.create` 时为带会话对象的 `interaction.created`）；音频为 `output.audio.start`（`mime_type`、`stream_id`）、`output.audio.append`（`data`）与 `output.audio.stop`；转写按片段 ID 为 `output.transcript.start`（`transcript_id`、`source` 为 `user` 或 `model`）、`output.transcript.delta`（`text`、`transcription_type` 为 `final` 或 `interim`）与 `output.transcript.stop`（同一来源换片段、一轮结束或会话结束时）；函数调用为 `function_call`（`call_id`、`name`、`arguments`）；上游到达单连接时长上限（`google.rpc.Code` `1`）时发 `interaction.requires_reconnection` 后以 1000 关闭，客户端重新连接同一会话后沿用已有对话的文字记录；一轮结束（“Interactions Live 会话”节的 turn complete）时先发 `output.audio.stop` 与 `output.transcript.stop`，再发 `interaction.status_update`（`status: "idle"`）；错误为 `error`（`error.code`、`error.message`）后按标准 Live 端点的关闭码关闭连接。

### Live 与 Robotics 公开帧

连接升级后 10 秒内发送 setup：

```json
{
  "type": "setup",
  "model": "gemini-live-model",
  "input_modalities": ["text", "audio", "image"],
  "output_modalities": ["audio"],
  "tools": [{"name":"get_weather","description":"...","parameters":{"type":"object"}}],
  "session_token": "",
  "system_instruction": "Answer briefly.",
  "voice": "Zephyr",
  "language_code": "en-US",
  "media_resolution": "medium",
  "thinking_level": "minimal",
  "context_window_compression": {"trigger_tokens": 104857, "target_tokens": 52428},
  "google_search": false,
  "proactive_audio": false,
  "proactive_video": false,
  "enable_affective_dialog": false,
  "turn_coverage": "only_activity"
}
```

Live input modalities 是 text/audio/image 的非空子集，数组不接受空字符串或重复项。各类模型的模态与可用配置：

| 模型 | input | output | 可用配置 |
| --- | --- | --- | --- |
| 普通 Live 模型 | text/audio/image 子集 | `["audio"]` | tools |
| 实时翻译模型（能力码 46） | text/audio/image 子集 | `["audio"]` | `translation`（必需） |
| 实时转录模型（能力码 77） | text/audio/image 子集 | `["text"]` | `transcription`（可选） |
| Robotics | `["text"]` | `["text"]` | tools |
| 实时音乐模型 | `["text"]` | `["audio"]` | 无 |

- 实时翻译模型的 `translation` 为 `{"target_language_code":"es","echo_target_language":false}`；输入音频的原文经 `input_transcription`、译文经 `output_transcription` 与 `media` 返回
- 实时转录模型的 `transcription` 接受 `language_codes`、`custom_vocabulary`、`smart`、`source_text`、`word_timestamps`、`speaker_labels`；setup 同时支持 `automatic_activity_detection`、`activity_handling`、`interim_transcript_timestamp_enabled`、`session_resumption` 与 `context_window_compression`；转写经 `interim_input_transcription`（当前累计文本）与 `input_transcription`（最终文本）返回
- tools、translation 与 transcription 只在上表列出的模型上可用，其他组合返回 `invalid_request`

setup 的生成设置：

| 字段 | 取值 | 上游位置 |
| --- | --- | --- |
| `system_instruction` | 文本 | setup field 3 |
| `voice` | 声音名，默认取模型目录的默认 voice，实时翻译模型默认不选 | configuration 索引 15 |
| `language_code` | 对话模型语音 BCP-47 语言代码（仅对话模型） | configuration 索引 15 field 2 |
| `media_resolution` | `low`、`medium`、`high`，默认 `medium` | configuration 索引 17 |
| `thinking_level` | `minimal`、`low`、`medium`、`high` | configuration 索引 16 |
| `context_window_compression` | `{trigger_tokens,target_tokens}`；对话模型缺省的一项取默认值，实时转录模型只写入请求给出的项 | setup field 8 |
| `google_search` | boolean | setup field 4 的 Google Search Tool |
| `proactive_audio` | boolean | setup field 12 的 `proactiveAudio` |
| `proactive_video` | boolean | setup field 12 的 `proactiveVideo` |
| `enable_affective_dialog` | boolean | configuration 索引 19 |
| `turn_coverage` | `only_activity`、`all_input`、`audio_activity_and_all_video` | setup field 6 |

- 普通 Live 对话模型接受全部十一项
- 实时翻译模型只接受其中的 `system_instruction` 与 `voice`；实时转录模型接受 `system_instruction` 与 `context_window_compression`（`media_resolution` 忽略），其余项返回 `invalid_request`
- Robotics 与实时音乐模型不接受这十一项，带上时返回 `invalid_request`
- `proactive_audio`、`proactive_video`、`enable_affective_dialog` 与 `turn_coverage` 还要求模型目录带有对应的能力码，见 [ListModels](#listmodels)
- 系统指令按生成请求的系统提示规则改写后发送，并参与 setup 的 binding
- 上下文达到 `trigger_tokens` 时，上游把上下文缩减到 `target_tokens`

setup 之后的客户端对象统一字段为 `type`、可选 `text`、`mime_type`、Base64 `data`、`tool_responses`、`system_instruction`、`tools`、`google_search`、`weighted_prompts`、`music_config`、`playback_control`。各帧字段：

| type | 字段 |
| --- | --- |
| `text` | `text` |
| `audio` | `mime_type:"audio/pcm"`（可选 `;rate=8000..192000`，非 16 kHz 时在服务内重采样为 16 kHz 后以 `audio/pcm` 发送上游）、`data` |
| `image` | `mime_type:"image/jpeg"`、`data` |
| `media_end` | 无附加字段 |
| `activity_start`、`activity_end` | 无附加字段，配合手动活动检测（`automatic_activity_detection.disabled:true`）标示语音起止 |
| `tool_response` | `tool_responses:[{id,name,content,will_continue?}]` |
| `context_update` | 可选 `system_instruction`、`tools`、`google_search` |
| `music_prompts` | `weighted_prompts:[{text,weight}]` |
| `music_config` | `music_config` 对象，字段同 Gemini API `LiveMusicGenerationConfig` |
| `playback` | `playback_control:"play"\|"pause"\|"stop"\|"reset_context"` |
| `close` | 无附加字段 |

- `text` 帧要求 setup 声明 text 输入，`tool_response` 帧要求 setup 声明 tools，`music_prompts` 的 text 非空
- `audio` 与 `image` 省略 `mime_type` 时分别使用 `audio/pcm` 与 `image/jpeg`
- `music_config` 的键可用 snake_case 或 camelCase
- 实时音乐会话只接受 `music_prompts`、`music_config`、`playback` 与 `close`，Live 与 Robotics 会话不接受这三种帧
- `context_update` 在会话进行中更新系统指令与工具：缺省的字段不更新，`tools` 与 `google_search` 整体替换工具，`tools` 为空数组且 `google_search` 为假时清空工具；系统指令与工具的更新分别要求模型目录带有能力码 100 与 101；走 `createInteractionBidiStream` 的模型按“Interactions Live 会话”节重建会话
- `tool_response` 批量发送函数结果，保留调用的 `id` 与 `name`
- setup 的函数声明可带 `behavior`：`NON_BLOCKING` 的函数在模型继续对话时异步执行；对它的调用回复 `will_continue: true` 的中间结果后，同一调用还能继续回复，最后一次回复省略 `will_continue`

`tool_response` 示例：

```json
{"type":"tool_response","tool_responses":[{"id":"call-1","name":"get_weather","content":{"temperature":26}}]}
```

服务端对象字段全集：

```json
{
  "type": "text",
  "model": "gemini-live-model",
  "text": "...",
  "mime_type": "audio/l16;rate=24000",
  "data": "<BASE64>",
  "grounding": {},
  "transcription": {"text":"...","finished":true,"duration_ms":1000,"language_code":"en"},
  "tool_call": {"id":"call-1","name":"get_weather","arguments":{}},
  "tool_call_ids": ["call-1"],
  "session_token": "...",
  "resumable": true,
  "time_left": "30s",
  "raw": {},
  "error": "...",
  "code": "...",
  "retryable": true
}
```

按 type 使用对应字段：

| type | 字段 |
| --- | --- |
| `session_opened` | `model` |
| `setup_complete`、`interrupted`、`generation_complete`、`turn_complete`、`closed` | 无 |
| `text`、`thought` | `text` |
| `media` | `mime_type`、`data` |
| `grounding` | `grounding` |
| `input_transcription`、`output_transcription`、`interim_input_transcription` | `transcription` |
| `tool_call` | `tool_call` |
| `tool_call_cancellation` | `tool_call_ids` |
| `session_resumption` | `session_token`、`resumable` |
| `go_away` | 可选 `time_left`、`raw` |
| `usage`、`provider` | `raw` |
| `error` | `error`、`code`、`retryable`、可选 `raw` |

首帧或后续客户端字段无效时发送 `{type:"error",code:"invalid_request",error:"..."}`。权益不足、候选账户均在冷却与生成服务已停止时，`code` 与 HTTP 错误表的 OpenAI 列相同。上游丢失会话而没有重建时 `code` 为 `session_lost`，重新连接即可开始新的会话。上游错误保留原始 `error` 内容。客户端单帧上限 8 MiB，超限发送 WebSocket close code 1009。每次写操作上限 10 秒；会话结束等待读取和发送 goroutine（Go 协程）的上限各 5 秒。

流式端点使用 `text/event-stream`，每个 SSE frame 以空行结束；Gemini 不带 `alt=sse` 的请求返回 JSON 数组：

| 协议 | 首事件 | 内容序列 | usage | 终止事件 |
| --- | --- | --- | --- | --- |
| OpenAI Chat | assistant role chunk | chat completion delta | `include_usage=true` 时位于 finish chunk 之后 | `data: [DONE]` |
| OpenAI Responses | `response.created`、`response.in_progress` | output item / content part / delta / done | 完成 response 的 `usage` | `response.completed` 或 `response.incomplete` |
| Anthropic | `message_start` | `content_block_start`、delta、`content_block_stop` | `message_delta.usage` | `message_stop` |
| Gemini | candidate Part | `GenerateContentResponse` 增量 | 最后一帧 `usageMetadata` | 最后一帧 finish reason |

流式响应距上一次写出满 10 秒时发送心跳，均立即 flush：

| 协议 | 心跳 |
| --- | --- |
| OpenAI 各接口、Interactions | SSE 注释帧 `: ping` |
| Responses | 写出开场事件后重发序号为 1 的 `response.in_progress` 事件 |
| Anthropic | `ping` 事件 |
| Gemini SSE | 空帧 `\n\n`（官方 SDK 按 `\n\n` 切帧时跳过） |

- 流式响应头带 `X-Accel-Buffering: no`，经 nginx 反向代理时逐帧转发
- 图片与转写的流式请求在首个结果晚于 10 秒时先由心跳写出响应头，之后的错误以 SSE 错误事件返回
- OpenAI Chat 先发送 assistant role chunk，Responses 先发送 `response.created` 与 `response.in_progress`，Anthropic 先发送 `message_start`；这些起始事件在账户调度期间即可到达客户端
- Gemini 的首个帧来自上游语义事件或保活空帧

公开适配规则：

| 规范事件 | OpenAI Chat | Responses | Anthropic | Gemini |
| --- | --- | --- | --- | --- |
| text | message/content delta | output_text | text block | candidate text Part |
| reasoning | `reasoning_content` | reasoning summary，请求设置 `reasoning.summary` 时输出 | thinking block，请求启用 `thinking` 时输出 | thought Part，`includeThoughts` 为 true 时输出 |
| function | `tool_calls`，旧式 `functions` 请求为 `function_call` | function_call item | tool_use block | functionCall Part |
| function result | tool message | function_call_output | tool_result | functionResponse Part |
| code execution | 可读 Markdown | code_interpreter item | text block | executableCode/result Part |
| grounding/citation | annotations | output annotations | text sources | groundingMetadata |
| media | data URL、`/media/` URL 或媒体端点 | output content | content block | inlineData Part |
| usage | prompt/completion/total | input/output/total | input/output | prompt/candidates/thoughts/total |

Responses 媒体使用 image generation item。

OpenAI Chat 与 Anthropic Messages 使用 Markdown 图片承载生成图片：`MEDIA_OUTPUT=inline` 时为 data URL，`url` 时为本服务的 `/media/<文件名>` URL。客户端把 assistant 正文回传下一轮时，适配器将其中的 data URL 图片与本服务已保存的媒体 URL 图片恢复为 inline data Part，保留图片多轮上下文。

- `GET /media/<文件名>` 返回保存的媒体，跳过 API key 校验，响应带 immutable 缓存头
- 媒体目录在服务启动时与写入新文件后按总量 1 GB 回收，从最久未使用的文件开始删除；写入同一内容、读取与对话回传都刷新使用时间
- 已删除的文件返回 404，回传中指向它的链接保留为文本
- 图片 Base64 支持标准与 URL-safe 字母表、可选填充及 CR/LF 换行；图片前后的文本保持原顺序

`YOUTUBE_LINKS=true` 时，用户文本中的 `youtu.be/<ID>`、`youtube.com/watch?v=<ID>`、`/shorts/<ID>`、`/live/<ID>` 和 `/embed/<ID>` 会转换为 `video/*` 外部媒体 part，并从用户 text part 中移除；重复 URL 合并为一个附件。`YOUTUBE_LINKS_PROCESSING=agentic` 时，转换出的视频附件在所选模型支持 `agentic_video` 能力时设置 `mediaProcessing: "AGENTIC"`；`default` 时与省略 `mediaProcessing` 的视频相同，见 [Gemini GenerateContent](#gemini-generatecontent)。请求中显式设置的 `mediaProcessing` 优先。

文本中的链接由 ASCII URL 字符组成，遇到空白、引号、尖括号、反引号与非 ASCII 字符结束；`<ID>` 为 11 位字母、数字、`-` 与 `_`，不符合的链接保留为文本。OpenAI `video_url`/`input_video`、Anthropic URL source 与 Gemini `fileData.fileUri` 使用相同的外部媒体编码。

OpenAI Responses 的 `previous_response_id` 与 Interactions 的 `previous_interaction_id` 共用最多 256 个响应节点并重建完整 contents，已结束的节点保存在 `runtime/states.db`，服务重启后仍可续接。Drive 与视频资源绑定持久化到磁盘。

- `GET /v1/responses/{id}` 返回完整响应对象
- `DELETE /v1/responses/{id}` 返回 `{"id":"resp_...","object":"response","deleted":true}`，以它为 `previous_response_id` 的已保存响应保留完整上下文
- `POST /v1/responses/{id}/cancel` 终止进行中的 `background:true` 响应并返回保存的 `status:"cancelled"` 对象，流式事件记录在取消处结束、没有终止事件；已结束的后台响应返回其最终对象，其他响应返回 400
- `GET` 带 `stream=true` 只用于 `background:true` 且 `stream:true` 创建的响应，其他已保存响应返回 400，`starting_after` 不是非负整数时返回 400
- 未保存、已淘汰或已删除的 ID 返回 404 `not_found`

`GET /v1/responses/{id}/input_items` 返回 `{"object":"list","data":[...],"first_id":...,"last_id":...,"has_more":...}`，按续接顺序列出前序响应的输入项与输出项及本次输入项。

`order` 为 `asc` 或 `desc`（默认），`limit` 为 1–100（默认 20），`after` 与 `before` 取列表中的项 ID，不在列表中时返回 400。

字符串输入与字符串 content 展开为 `input_text`（assistant 为 `output_text`）内容数组；缺少 ID 的 message 项编号为 `msg_<响应 ID>_<序号>`，其他项为 `item_<响应 ID>_<序号>`。

`POST /v1/responses/input_tokens` 接受 `POST /v1/responses` 的 input、instructions、tools 与 `previous_response_id`，经同一转换与前序上下文拼接后调用上游 CountTokens，不发起生成；省略 `model` 时使用前序响应的模型。

模型、参数、账户与上游错误按下方状态表投影。客户端取消会关闭上游 reader并释放账户租约。

错误对象与状态语义：

Gemini 列中注明状态码的行以该状态码返回；Interactions 路由与不带 `alt=sse` 的 `streamGenerateContent` 的错误对象外层为数组。

| 情况 | HTTP | OpenAI | Anthropic | Gemini |
| --- | ---: | --- | --- | --- |
| 参数、Schema、tool choice 无效 | 400 | `invalid_request` | `invalid_request_error` | `INVALID_ARGUMENT` |
| 没有符合条件的账户 | 400 | `account_required` | `invalid_request_error` | `INVALID_ARGUMENT` |
| 启用账户的权益都不满足模型 AccessModes | 403 | `account_required` | `permission_error` | `PERMISSION_DENIED` |
| 支持请求的账户均不可调度 | 503 | `account_unavailable` | `api_error` | `UNAVAILABLE` |
| 本地 API key 无效 | 401 | `invalid_api_key` | `authentication_error` | 400 `INVALID_ARGUMENT`，`details` 为 `API_KEY_INVALID` 的 ErrorInfo 与 LocalizedMessage |
| 没有带 API key | 401 | `invalid_api_key` | `authentication_error` | 403 `PERMISSION_DENIED` |
| 模型或方法不存在 | 404 | `model_not_found` | `not_found_error` | `NOT_FOUND` |
| 本地文件不存在 | 404 | `file_not_found` | `not_found_error` | `NOT_FOUND` |
| 输入 token 超过模型上限（上游原文含 `The input token count exceeds the maximum number of tokens allowed`） | 400 | `context_length_exceeded` | `invalid_request_error`，消息以 `prompt is too long: ` 开头 | `INVALID_ARGUMENT` |
| 上游拒绝权限（官网跳转拒绝页的地区、年龄与 Workspace 原因，生成请求的 400 `User location is not supported for the API use.`，或协议错误码不为 7） | 403 | `upstream_error` | `permission_error` | `PERMISSION_DENIED` |
| 换号用尽且最后一次失败为上游暂时拒绝账户（403、协议错误码 7）或认证失败（401），包括首个事件之后的这两类失败；被拒账户最早在 1 分钟内恢复时带 `Retry-After`，Gemini 错误体带 `RetryInfo` | 503 | `account_unavailable` | `api_error` | `UNAVAILABLE` |
| 视频仍在生成 | 409 | `video_not_ready` | `api_error` | `INTERNAL` |
| 文件超过 512 MiB | 413 | `file_too_large` | `request_too_large` | `INTERNAL` |
| 上游配额或限流（上游给出重试时长时带 `Retry-After`，Gemini 错误体带 `RetryInfo`） | 429 | `rate_limit_exceeded` | `rate_limit_error` | `RESOURCE_EXHAUSTED` |
| 候选账户均在冷却或已因额度失败（条件见表下；带 `Retry-After`，Gemini 错误体带 `RetryInfo`） | 429 | `rate_limit_exceeded` | `rate_limit_error` | `RESOURCE_EXHAUSTED` |
| 上游过载 | 529 | `upstream_error` | `overloaded_error` | `INTERNAL` |
| 当前客户端请求被管理端取消 | 503 | `request_canceled` | `api_error` | `UNAVAILABLE` |
| 生成服务已停止，包括停止时进行中的请求 | 503 | `service_stopped` | `api_error` | `UNAVAILABLE` |
| 生成服务正在启动且模型目录尚未就绪 | 503 | `service_starting` | `api_error` | `UNAVAILABLE` |
| 上游连续 `REQUEST_TIMEOUT` 没有数据 | 504 | `upstream_error` | `timeout_error` | `DEADLINE_EXCEEDED` |
| 传输、Content-Type、解码或缺失终态 | 502 | `upstream_error` | `api_error` | `INTERNAL` |
| 上游以内容策略类原因结束生成或以 `other`、`image_safety` 拦截请求 | 502 | `upstream_error` | `api_error` | `INTERNAL` |
| 上游异常结束、重新生成后仍如此且没有输出 | 502 | `upstream_error` | `api_error` | 200 与对应 `finishReason` |
| 上游按输入本身拦截请求（`safety`、`blocklist`、`prohibited_content`） | 400 | `invalid_prompt` | `invalid_request_error` | 200 与 `promptFeedback` |

- “没有符合条件的账户”指候选耗尽且没有符合方法与能力的账户，或请求指定的账户与引用资源所属的账户不同
- 权益不满足时错误消息写明模型需要的权益：`1` 为付费 API key，`3` 为 Google AI Pro 或 Ultra 订阅，`4` 为 Google AI Ultra 订阅
- “支持请求的账户均不可调度”指这些账户都处于需要重新登录、服务受限、不可用或已停用状态，错误消息按状态给出账户数，例如 `No account can serve this request (accounts sign-in required: 2, service restricted: 1)`
- 管理端启动生成服务期间到达的公开 API 请求等启动结束再处理；生成服务处于 `STOPPED` 时，生成与计数端点返回 `service_stopped`，错误消息说明在管理页面点击“启动服务”或开启“自动启动生成服务”
- OpenAI 错误对象的 `type` 在参数、认证、权限与资源不存在时为 `invalid_request_error`，429 为 `requests`，其余为 `server_error`；`param` 为 `null`
- Responses 流中的 `response.failed` 的 `error.code` 取官方枚举：429 为 `rate_limit_exceeded`，400 为 `invalid_prompt`，其余为 `server_error`；输入 token 超过模型上限时为 `context_length_exceeded`
- 错误消息为英文：上游错误为上游原文，例如 `You've reached your usage limit…`；服务自身的错误为英文说明，5xx 只给出最内层原因；消息中的邮箱地址写作 `[account]`；管理端请求记录保留完整原因，含上游方法、HTTP 状态、协议错误码与账户
- 可重试的 OpenAI 与 Anthropic 错误消息末尾另起一句 `Please try again in <秒数>s.`，秒数与 Retry-After 相同；已开始流式响应后的错误事件同样带这句，Gemini 流内错误对象带 RetryInfo
- “候选账户均在冷却或已因额度失败”指以下两种情况之一：
  - 候选账户均在冷却，本请求累计排队 1 分钟内没有账户恢复
  - 已试的账户都因额度失败，其余账户在冷却
- 返回这个 429 之前，请求先向套餐限额与每日限额冷却中的账户逐个发送一次。以下两种账户跳过，全部跳过时立即返回 429：
  - 拒绝过同样大或更小的请求，拒绝记录还在有效期内（5 到 60 分钟，见[开发文档](development.md#3-配置账户和持久状态)）
  - 收到过其他额度失败，该失败的冷却没有结束
- 一个请求依次在多个账户上撞限时，错误消息、Retry-After 与 RetryInfo 都取自其中最早恢复的账户，各账户自己的原因在管理端请求记录的各次尝试中
- 候选账户均在冷却时，消息在最早恢复时间后附上该冷却的类型与触发它的上游原文，例如 `Daily limit: … limit: 100, model: gemini-3.8-flash …`；原文中从当时起算的等待时长（`Please retry in …`、`(resets in …)`）略去
- OpenAI 与 Anthropic 的 5xx 错误消息（含已开始流式响应后的终止事件）在说明前加官方英文开头与冒号：503 为 `Service unavailable`，504 为 `Request timed out`，529 为 `Overloaded`，其余为 `Internal server error`

上游 RPC 的 HTTP 404 表示传输或上游失败，默认映射为 502；公开 404 对应本地模型目录或本地资源查找失败。客户端自身断开时，访问日志记录 499 并结束响应写入。

错误对象 raw body：

**OpenAI Chat / Responses**

```json
{
  "error": {
    "message": "Internal server error: Upstream stream interrupted: No completed frame before stream end",
    "type": "server_error",
    "param": null,
    "code": "upstream_error"
  }
}
```

**Anthropic**

```json
{
  "type": "error",
  "error": {
    "type": "api_error",
    "message": "Internal server error: Upstream stream interrupted: No completed frame before stream end"
  }
}
```

**Gemini**

```json
{
  "error": {
    "code": 502,
    "message": "Upstream stream interrupted: No completed frame before stream end",
    "status": "INTERNAL"
  }
}
```

已开始流式响应后的终止原文：

```text
# OpenAI Chat
data: {"error":{"message":"...","type":"server_error","param":null,"code":"upstream_error"}}

# OpenAI Responses
event: response.failed
data: {"response":{"id":"resp_...","object":"response","status":"failed","error":{"code":"server_error","message":"..."}}}

# Anthropic
event: error
data: {"type":"error","error":{"type":"api_error","message":"..."}}

# Gemini
{"error":{"code":502,"message":"...","status":"INTERNAL"}}
```

MakerSuite 错误解析：

| 来源 | 路径 | 公开结果 |
| --- | --- | --- |
| HTTP status | response status | 保留原状态码 |
| protocol code | `$[1][0]` | 映射到协议 error code/type/status |
| protocol message | `$[1][1]` | 写入公开错误的 `message` |
| 原始形状 | `[null,[code,message,...]]` | 解析后进入规范错误事件 |

请求生命周期：

| 阶段 | HTTP / SSE 行为 | 资源状态 |
| --- | --- | --- |
| response headers 前失败 | 返回对应 HTTP status 与协议 JSON error | 释放账户槽位 |
| SSE 已开始后失败 | 发送 OpenAI error、`response.failed`、Anthropic `error` 或 Gemini error frame | 关闭上游 reader并释放账户槽位 |
| 完成帧 | 输出 finish reason、usage 与协议终止事件 | 合并 Set-Cookie并释放账户槽位 |
| 客户端取消 | 结束上游读取 | 取消请求上下文并释放账户槽位 |

欢迎二次开发，如果对你有帮助，考虑给仓库点一个Star~
