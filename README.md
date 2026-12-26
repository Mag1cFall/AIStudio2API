<div align="center">

# AI Studio to OpenAI, Anthropic & Gemini Compatible API

<p align="center">
  <a href="README.md"><b>中文</b></a>
  &nbsp;|&nbsp;
  <a href="README_en.md">English</a>
</p>

<p>
  <b>一个基于 Go 的高性能代理服务</b><br>
  将 Google AI Studio 网页协议转换为 OpenAI、Responses、Anthropic 和 Gemini 兼容 API
</p>

<p>
  Playground 生成通道 &nbsp;•&nbsp;
  Build 代码助手对话通道 &nbsp;•&nbsp;
  多账户高并发<br>
  Camoufox 与 SpiderMonkey 双 WAA 后端 &nbsp;•&nbsp;
  Claude Code、Codex 等 Agent 客户端 &nbsp;•&nbsp;
  Nano Banana、TTS 与 Omni
</p>

</div>

<table>
  <tr>
    <td width="33%" valign="top"><picture><source media="(prefers-color-scheme: dark)" srcset="docs/images/accounts-dark.webp"><img src="docs/images/accounts-light.webp" alt="账户"></picture><br><b>账户</b><br>权益与状态</td>
    <td width="33%" valign="top"><picture><source media="(prefers-color-scheme: dark)" srcset="docs/images/usage-dark.webp"><img src="docs/images/usage-light.webp" alt="用量"></picture><br><b>用量</b><br>请求与费用</td>
    <td width="33%" valign="top"><picture><source media="(prefers-color-scheme: dark)" srcset="docs/images/logs-dark.webp"><img src="docs/images/logs-light.webp" alt="日志"></picture><br><b>日志</b><br>请求与速度</td>
  </tr>
  <tr>
    <td width="33%" valign="top"><picture><source media="(prefers-color-scheme: dark)" srcset="docs/images/models-dark.webp"><img src="docs/images/models-light.webp" alt="模型目录"></picture><br><b>模型目录</b><br>实时目录</td>
    <td width="33%" valign="top"><picture><source media="(prefers-color-scheme: dark)" srcset="docs/images/settings-dark.webp"><img src="docs/images/settings-light.webp" alt="设置"></picture><br><b>设置</b><br>页面改配置</td>
    <td width="33%" valign="top"><picture><source media="(prefers-color-scheme: dark)" srcset="docs/images/image-dark.webp"><img src="docs/images/image-light.webp" alt="图片生成"></picture><br><b>图片生成</b><br>文生图改图</td>
  </tr>
  <tr>
    <td colspan="3" valign="top"><picture><source media="(prefers-color-scheme: dark)" srcset="docs/images/chat-dark.webp"><img src="docs/images/chat-light.webp" alt="API 试用页" width="100%"></picture><br><b>API 试用页</b><br>官网同款对话页、思考过程与代码块</td>
  </tr>
</table>

**三步开始使用**：下载 [Releases](https://github.com/Mag1cFall/AIStudio2API/releases) 并启动 → 在“账户”页添加 Google 账户 → 点击“启动服务”，把 `http://127.0.0.1:2048` 作为 OpenAI、Anthropic 或 Gemini 客户端的 Base URL

## 🧩 Google 反代全家桶

三个项目分别接入 AI Studio、Gemini 网页版与 Antigravity，把各自的模型转为 OpenAI、Anthropic 与 Gemini 兼容接口，供 Claude Code、Codex 等 Agent 客户端和 SillyTavern 等酒馆前端使用。

<table>
  <tr>
    <td width="33%" valign="top">
      <p align="center"><a href="https://github.com/Mag1cFall/AIStudio2API"><img src="build/appicon.png" width="72" alt="AIStudio2API"></a><br>
      <a href="https://github.com/Mag1cFall/AIStudio2API"><b>AIStudio&shy;2API</b></a></p>
      官方 WAA proof 由 Camou&shy;fox 或进程内 Spider&shy;Monkey 生成，账户像在官网一样对话
    </td>
    <td width="33%" valign="top">
      <p align="center"><a href="https://github.com/Mag1cFall/Gemini-Web2API"><img src="https://raw.githubusercontent.com/Mag1cFall/Gemini-Web2API/main/internal/desktop/icon.png" width="72" alt="Gemini-Web2API"></a><br>
      <a href="https://github.com/Mag1cFall/Gemini-Web2API"><b>Gemini-Web&shy;2API</b></a></p>
      账户从本机 Chrome 一键导入，运行时只走纯 HTTP，未登录也能用访客会话
    </td>
    <td width="33%" valign="top">
      <p align="center"><a href="https://github.com/Mag1cFall/Antigravity2API"><img src="https://raw.githubusercontent.com/Mag1cFall/Antigravity2API/main/internal/desktop/icon.png" width="72" alt="Antigravity2API"></a><br>
      <a href="https://github.com/Mag1cFall/Antigravity2API"><b>Antigravity&shy;2API</b></a></p>
      只模拟官方 Windows 客户端，TLS、请求信封与伴随请求逐字段一致
    </td>
  </tr>
</table>

---

## 核心能力

- **双通道**: 每个账户经 Playground 生成；Build 应用代理是旧通道，上游已对账户停用其生成（`PROXY_GENERATION_DISABLED`），默认关闭，可在 `UPSTREAM_CHANNELS` 中启用；启用后经 Build 发送的生成请求返回上游原因；免费账户的两个通道共用同一模型的每日请求次数
- **Build 对话模型**: Build 对话面板可选的模型各提供一个 `<模型>-build`（如 `gemini-3.8-flash-build`，可在设置“运行与通道”中关闭），由 Build 写代码助手连同其系统提示词回复
  - 支持函数调用、工具结果续接与 Google 搜索，用量计入 Build 对话额度（免费请求或 Google AI 订阅额度）
  - 每个账户使用一个 Build 应用，同一段对话在应用中续接，服务重启后照常续接
  - ⚠️ 这类模型的每次请求都带有 Build 写代码助手自带的系统提示词注入，回答风格、格式与身份会受其影响；用过 `-build` 模型的账户曾被谷歌批量风控
  - 在设置“运行与通道”的“Build 对话专用账户”中选出几个账户后，`-build` 模型只用这些账户，其余模型不再使用它们，日常使用的账户与 `-build` 分开
- **多账户高并发**: 识别 Free、Pro、Ultra 与 Plus 权益，按实时模型目录在账户间轮询或优先复用
- **两种 WAA 后端**: 默认由服务进程内的 SpiderMonkey（Firefox 的 JavaScript 引擎）生成官方 proof，运行时不下载、不启动浏览器；设置 `WAA_BACKEND=camoufox` 后由 Camoufox 持有官方 WAA 生命周期
- **四套 API 协议**: OpenAI Chat Completions、OpenAI Responses、Anthropic Messages 与 Gemini GenerateContent；Responses 支持 `/v1/responses/compact` 与 `compaction`、`compaction_trigger` 输入项的上下文压缩，Anthropic Messages 支持 `context_management` 的工具结果与思考清理和阈值压缩
- **主流 Agent 客户端**: 支持 Claude Code、Codex、OpenCode、pi、omp、dsh、OpenClaw、Magpie、Antigravity CLI 的文件读写工具调用，Claude Code、Codex、omp 的原生联网搜索可直接使用

## 特性

- **原生流式响应**: 实时输出正文、思考摘要、函数调用、Google 工具、媒体和 usage
- **函数工具**: 四协议支持工具调用与续接、工具选择和严格参数校验；支持联合类型与开放参数定义
- **TTS 语音生成**: 支持 Gemini TTS 模型的单/多说话人音频生成
- **图片生成**: 支持 Nano Banana 图片生成
- **视频生成**: 视频长任务与图片转视频由 Gemini Omni 生成；Gemini Omni 通过四套生成接口接收文本、图片与视频输入，输出文本与 MP4 视频
- **Deep Research**: Pro 与 Ultra 账户可通过四套生成接口与 Interactions 的 `agent` 字段调用 Deep Research，输出研究过程、带引用的报告与图表
- **决策模型**: `gemini-decision-1` 经 `/v1beta/decisions` 对同一份输入一次回答多个是非、单选与评分问题，返回校准后的概率与置信度；输入可以是文本、图片、音频、视频与 PDF，只计输入 token；这个模型在 AI Studio 官网中隐藏，官网选中后只显示示例应用，本服务可以直接使用
- **YouTube 输入**: YouTube 视频 URL 作为外部视频附件读取；开启 `YOUTUBE_LINKS` 后，消息文本中的 YouTube 链接同样作为视频读取
- **视频理解设置**: Gemini 与 Interactions 支持逐视频的起止时间、0–24 FPS 范围内的正数采样率和静态/Agentic 处理；Agentic 返回服务端处理步骤并支持历史续接
- **智能模型切换**: 从 AI Studio 实时发现模型并按 `model` 字段路由；开启 `DISCOVER_HIDDEN_MODELS` 后，AI Studio 官网尚未公开的模型在确认账户能用后也会加入模型列表；在“模型目录”中可逐个选择模型是否在 API 中显示
- **Google 工具**: 支持 Search、Image Search、URL Context、Code Execution 和 Maps
- **Files 与 Transcribe**: 支持文件上传、查询、内容读取、删除和音频转录
- **Live 与 Robotics**: 通过 WebSocket 支持文本、音频、JPEG、媒体结束、工具调用、恢复和中断；Google Gen AI SDK 的 Live 客户端可直接连接
- **反指纹检测**: 为每个账户固定 Firefox 指纹与出口，官方 WAA 在 SpiderMonkey 的 Firefox 页面环境或 Camoufox 页面中运行
- **图形界面启动器**: 通过网页管理账户、服务启停、实时日志、模型、请求、用量统计（用过多把 API key 时可按 key 拆分）、按模型与账户查看的号池额度和配置，界面提供深色与浅色两种配色，以及简体中文、繁體中文、English、日本語、한국어、Français 与 Deutsch 七种语言
- **桌面版**: Windows、macOS 与 Linux 桌面应用在窗口中显示管理页面，关闭窗口后在系统托盘继续运行
- **在线更新**: 管理端“版本”页显示最新发行版本与更新说明，桌面版与 Linux、macOS、安卓命令行版一键下载并重启到新版本
  - 优先下载对应版本的二进制差分补丁，没有合适的补丁时下载完整发行包
  - Linux deb 安装时由系统弹出管理员认证
  - 新版本 1 分钟内没有启动时，浏览器中的管理页面提示重新打开程序与日志位置
- **模块化架构**: Go 负责协议、调度、API 与管理端，SpiderMonkey 或 Camoufox 负责 WAA 运行时，Camoufox 负责隔离登录

## 系统要求

- **Windows Release 运行**: Windows 10 或更高版本
  - 系统没有 WebView2 运行时时，桌面版询问是否从微软下载安装，进度显示在微软安装程序的窗口中
  - 安装期间管理页面可从托盘在浏览器中打开，安装完成后打开桌面窗口
  - 取消或安装失败时在默认浏览器中打开管理页面
- **macOS 桌面版**: macOS 13 或更高版本，Apple 芯片与 Intel 通用
- **Linux 桌面版**: GTK 3 与 WebKitGTK 4.1，例如 Ubuntu 22.04、Debian 12 或更新版本；deb 安装时一并安装这些依赖与 Camoufox 运行库，AppImage 另需下一行的 Camoufox 运行库
- **Linux Release 运行**: 解压 `linux-amd64.tar.gz` 后运行 `./aistudio2api`，Camoufox 需要 Firefox 系运行库与 Xvfb，Debian/Ubuntu 执行 `sudo apt-get update && sudo apt-get satisfy -y "libgtk-3-0, libasound2t64 | libasound2, libx11-xcb1, xvfb"`
- **安卓 Release 运行**: Android 8.0 或更高版本、64 位 ARM，在 Termux 中运行，见 [方式五](#方式五安卓termux)
- **源码运行**:
  - Go 1.27.5+、Node.js 22.18+、24.11+ 或 26+，以及配套 npm
  - C/C++ 编译器：Windows 为 [llvm-mingw](https://github.com/mstorsjo/llvm-mingw/releases) 的 UCRT 版 clang，macOS 为 Xcode Command Line Tools，Linux 为 [Zig](https://ziglang.org/download/) 0.16
  - 当前平台的 SpiderMonkey 与 libwebp 静态库，分别从 [Mag1cFall/firefox](https://github.com/Mag1cFall/firefox/releases) 与 [Mag1cFall/libwebp](https://github.com/Mag1cFall/libwebp/releases) 的 Releases 下载
- **操作系统**: Windows、macOS、Linux、安卓（Termux）
- **内存**:
  - SpiderMonkey 后端（默认）：单账户在 macOS 上约 100 MB、Windows 与 Linux 上约 150 MB，每增加一个常驻预热账户约增加 55 MB
  - Camoufox 后端：单账户在 Windows 与 macOS 上约 0.5 GB、Linux 上约 0.7 GB，每增加一个常驻预热账户约增加 0.4 GB
- **CPU**: SpiderMonkey 后端空闲时几乎不占用，Camoufox 后端空闲时每个常驻预热账户约占单核的 0.5%；两个后端每个请求的 CPU 时间都在 0.1 秒以内
- **网络**: 稳定的互联网连接访问 Google AI Studio

## 安装步骤

### 方式一：Windows 一键启动（推荐）

从 [Releases](https://github.com/Mag1cFall/AIStudio2API/releases) 下载 `windows-amd64.zip` 发布包，解压后双击 `aistudio2api.exe`：

- 管理页面在桌面窗口中打开；启动时先显示启动画面，管理服务就绪后进入管理页面
- 关闭窗口后程序在系统托盘继续运行：双击托盘图标显示窗口，右键打开托盘菜单；菜单可以显示窗口、在浏览器中打开管理页面、开关开机自启动或退出
- 再次双击 `aistudio2api.exe` 唤回已运行的窗口
- 删除程序前先在托盘菜单关闭开机自启动；删除解压目录后，`%LocalAppData%\AIStudio2API\` 中的窗口数据与账户锁文件需要手动删除

从源码启动时：

```powershell
git clone https://github.com/Mag1cFall/AIStudio2API.git
cd AIStudio2API
copy .env.example .env
cd web
npm ci
npm run build
cd ..
mkdir spidermonkey
curl.exe -L -o spidermonkey\windows.tar.gz https://github.com/Mag1cFall/firefox/releases/download/v159.0-aistudio2api.7/spidermonkey-v159.0-aistudio2api.7-windows-amd64.tar.gz
tar -xzf spidermonkey\windows.tar.gz -C spidermonkey
mkdir libwebp
curl.exe -L -o libwebp\libwebp.tar.gz https://github.com/Mag1cFall/libwebp/releases/download/v1.6.0-aistudio2api.1/libwebp-v1.6.0-aistudio2api.1-windows-amd64.tar.gz
tar -xzf libwebp\libwebp.tar.gz -C libwebp
$env:CC = "x86_64-w64-mingw32-clang"
$env:CXX = "x86_64-w64-mingw32-clang++"
$env:CGO_CPPFLAGS = "-I$PWD\spidermonkey\include -I$PWD\libwebp\include"
$env:CGO_LDFLAGS = "-L$PWD\spidermonkey\lib -L$PWD\libwebp\lib"
go build -o aistudio2api.exe ./cmd/aistudio2api
.\aistudio2api.exe
```

`x86_64-w64-mingw32-clang` 来自 llvm-mingw 的 `ucrt-x86_64` 包，解压后把其中的 `bin` 目录加入 `PATH`。

`WAA_BACKEND=camoufox` 时，程序在管理服务启动后于后台下载当前平台的 Camoufox 到 `runtime/camoufox/`，生成服务在下载完成后就绪；默认的 SpiderMonkey 后端在第一次使用浏览器登录时下载。下载期间管理页面显示进度，公开 API 请求返回说明下载进度的 503：

- 下载经 `PROXY` 的第一个代理发出，未设置时使用系统代理
- 下载中断或连续 30 秒收不到数据时，管理页面显示原因并可重试，重试从已下载的部分继续
- 可通过 `CAMOUFOX_PATH`（可执行文件本体或安装目录）或 `CAMOUFOX_VERSION`（`Mag1cFall/camoufox` 的浏览器 Release 标签）自定义 Camoufox，两项同时填写时以 `CAMOUFOX_PATH` 为准；账户指纹始终按内置版本生成，选用其他版本时管理页面与服务日志会提示版本不一致且不建议，缺失自建改动的功能在用到时报出原因；Linux 与 macOS 在首次使用 Camoufox 登录、验证或启用 `WAA_BACKEND=camoufox` 时自动下载或复用 `runtime/camoufox-win-fonts/` 补齐 Windows 指纹字体

### 方式二：macOS 与 Linux 桌面版

macOS 从 Releases 下载 `darwin-universal.dmg`，打开后把 `AIStudio2API.app` 拖入“应用程序”。应用使用 ad-hoc 签名，首次打开被系统拦截时，在“系统设置 → 隐私与安全性”中点击“仍要打开”，或执行：

```bash
xattr -dr com.apple.quarantine /Applications/AIStudio2API.app
```

macOS 版关闭窗口后在菜单栏继续运行：单击菜单栏图标显示窗口，右键打开菜单，点 Dock 图标或从“应用程序”再次打开时显示窗口。

Linux 下载 `linux-amd64.AppImage` 赋予执行权限后运行，或安装 `linux-amd64.deb` 后从应用菜单启动 AIStudio2API：

```bash
chmod +x aistudio2api-<版本>-linux-amd64.AppImage
./aistudio2api-<版本>-linux-amd64.AppImage
sudo apt install ./aistudio2api-<版本>-linux-amd64.deb
```

桌面版的 `.env`、`auth/` 与 `runtime/` 位置：

- macOS：`~/Library/Application Support/AIStudio2API/`
- Linux：`~/.config/AIStudio2API/`

删除应用前先在托盘菜单关闭开机自启动；删除应用后，上面的目录与用户缓存目录中的 `AIStudio2API/`（macOS 为 `~/Library/Caches/AIStudio2API/`，Linux 为 `~/.cache/AIStudio2API/`）保留，需要时手动删除。

`setup` 等命令在终端中运行桌面版的可执行文件，例如 `/Applications/AIStudio2API.app/Contents/MacOS/aistudio2api setup --login`；deb 安装的可执行文件为 `aistudio2api`。

### 方式三：Linux 与 macOS 源码构建

#### 1. 安装依赖

- Go 1.27.5 或更高版本
- Node.js 22.18+、24.11+ 或 26+，以及配套 npm
- C/C++ 编译器：macOS 为 Xcode Command Line Tools，Linux 为 [Zig](https://ziglang.org/download/) 0.16

#### 2. 克隆项目

```bash
git clone https://github.com/Mag1cFall/AIStudio2API.git
cd AIStudio2API
cp .env.example .env
```

#### 3. 构建并运行

```bash
cd web
npm ci
npm run build
cd ..
arch=$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')
platform=$([ "$(uname -s)" = Darwin ] && echo darwin || echo linux)
mkdir -p spidermonkey
curl -L https://github.com/Mag1cFall/firefox/releases/download/v159.0-aistudio2api.7/spidermonkey-v159.0-aistudio2api.7-$platform-$arch.tar.gz | tar -xz -C spidermonkey
mkdir -p libwebp
curl -L https://github.com/Mag1cFall/libwebp/releases/download/v1.6.0-aistudio2api.1/libwebp-v1.6.0-aistudio2api.1-$platform-$arch.tar.gz | tar -xz -C libwebp
export CGO_CPPFLAGS="-I$PWD/spidermonkey/include -I$PWD/libwebp/include" CGO_LDFLAGS="-L$PWD/spidermonkey/lib -L$PWD/libwebp/lib"
if [ "$platform" = darwin ]; then
  go build -o aistudio2api ./cmd/aistudio2api
else
  target=$(uname -m)-linux-musl
  CC="zig cc -target $target" CXX="zig c++ -target $target" go build -tags netgo,osusergo -ldflags="-linkmode external -extldflags -static" -o aistudio2api ./cmd/aistudio2api
fi
./aistudio2api
```

Linux 与 macOS 同样在需要时自动准备对应平台的 Camoufox。

### 方式四：Docker

```bash
mkdir aistudio2api && cd aistudio2api
curl -fsSLO https://raw.githubusercontent.com/Mag1cFall/AIStudio2API/main/docker-compose.yml
mkdir data
cat > data/.env <<'EOF'
PROXY_API_KEY=<API key>
ADMIN_AUTH_ENABLED=true
ADMIN_PASSWORD=<管理密码>
EOF
docker compose up -d
```

镜像支持 linux/amd64 与 linux/arm64，服务在容器内监听 `0.0.0.0:2048`。`data/` 保存 `.env`、`auth/` 与 `runtime/`，Camoufox 后端首次启动时把 Camoufox 下载到 `data/runtime/camoufox/`；迁移已有安装时把这三项复制到 `data/`。容器以 root 运行，服务写入 `data/` 的文件属于 root，Linux 宿主机上用 `sudo` 编辑。

- 端口对外开放时设置 `PROXY_API_KEY`；从容器外打开管理页面需要 `ADMIN_AUTH_ENABLED=true` 与管理密码，用户名默认为 `admin`
- 添加账户：在管理页面“添加账户”中选择“浏览器登录”，在管理页面打开的登录窗口中登录 Google；也可以粘贴 Cookie，或把能登录 Google 的电脑上的 `auth/<Google 邮箱>/` 复制到 `data/auth/`
- `PROXY` 与账户代理从容器内访问，代理运行在宿主机时填写宿主机的局域网地址，并允许代理接受局域网连接
- 容器时区为 UTC，日志时间与用量页的按日统计取容器时区，在 `docker-compose.yml` 中加入 `environment: { TZ: <IANA 时区> }` 改用其他时区；新账户的语言与时区按出口 IP 的地理位置填写，也可在账户页单独设置
- 修改 `data/.env` 后执行 `docker compose restart`；更新镜像执行 `docker compose pull && docker compose up -d`；在源码目录中执行 `docker compose up -d --build` 从源码构建
- 仅使用默认的 SpiderMonkey 后端、不需要容器内浏览器登录与 Camoufox 后端时，可将 `docker-compose.yml` 中的镜像标签改为 `ghcr.io/mag1cfall/aistudio2api:slim`（或 `:<版本>-slim`）
  - 精简镜像基于 Alpine、不含 GTK 与 Xvfb 运行库，镜像体积显著更小
  - 从源码构建精简镜像执行 `docker build --target slim .`

### 方式五：安卓（Termux）

在 [Termux](https://github.com/termux/termux-app#installation) 的主目录中执行，手机共享存储中的程序不能运行：

```bash
version=$(curl -fsSLo /dev/null -w '%{url_effective}' https://github.com/Mag1cFall/AIStudio2API/releases/latest | sed 's#.*/##')
curl -L https://github.com/Mag1cFall/AIStudio2API/releases/download/$version/aistudio2api-$version-android-arm64.tar.gz | tar -xz
cd aistudio2api-$version-android-arm64
./aistudio2api
```

- 在手机浏览器中打开 `http://127.0.0.1:2048`；执行 `termux-wake-lock` 后服务在锁屏时继续运行
- 切到其他应用后手机系统可能暂停 Termux，页面没有回应；在手机的电池或应用设置中允许 Termux 在后台运行
- 添加账户用“粘贴 Cookie”，或把电脑上的 `auth/<Google 邮箱>/` 复制到程序目录的 `auth/` 后重新启动程序；浏览器登录与 Camoufox 后端没有安卓版

从源码构建的步骤见 [开发与贡献](docs/development.md#1-环境首次配置与启动)。

## 快速开始

### 首次使用（需要认证）

1. **启动程序**:
   - Windows 双击 `aistudio2api.exe`
   - macOS 与 Linux 桌面版从应用程序启动，命令行版运行 `./aistudio2api`
   - 桌面版在窗口中打开管理页面，命令行版在浏览器中打开 `http://127.0.0.1:2048`
   - 页面初始状态为 `STOPPED`，默认显示“日志”页面

2. **添加首个账户**: 在“账户”页面点击“添加账户”
   - Windows 选“从 Chrome 导入”，勾选本机 Chrome 中已登录的 Google 账户
   - macOS 与 Linux 选“浏览器登录”，在弹出的窗口中登录 Google
   - 其余方式见 [账户管理](#账户管理)，命令行导入见 [命令](#命令) 的 `setup`

3. **启动 API**:
   - 点击“启动服务”启动数据面
   - 状态依次显示 `LAUNCHING` 和 `RUNNING`；`LAUNCHING` 期间可以点击“停止服务”取消启动
   - 在“日志”页面确认账户、模型和请求状态
   - API 默认监听 `http://127.0.0.1:2048`

4. **发出请求**: 按 [API 使用](#api-使用) 配置客户端

更多账户同样在“账户”页面添加，各种添加方式、账户状态与可用操作见 [账户管理](#账户管理)。

### 日常使用（已有认证）

1. 桌面版双击 `aistudio2api.exe` 或从应用程序启动；命令行版运行 `./aistudio2api`
2. 点击“启动服务”启用 API；设置 `AUTO_START=true` 后，程序启动时自动启动服务；启动与停止期间侧栏显示当前步骤与已用时间
3. 点击“停止服务”会取消正在进行的启动或活动请求并关闭 WAA Worker，管理页面与日志保持可用
4. 再次点击“启动服务”即可恢复 API

设置的生效时机：

- 绝大多数设置保存后对下一次请求立即生效（包括本地 API 密钥、管理登录、默认代理与代理池、上游通道、隐藏模型探测、超时、首字对冲、换号策略、请求改写与日志设置）；进行中的请求沿用开始时的设置，默认代理、`CAMOUFOX_HEADED` 与 `CAMOUFOX_BROWSER_MODE` 变更会在各账户在途请求结束后自动切换 Worker
- 重启生成服务后生效：`WAA_BACKEND` 与 `AISTUDIO_AUTH_STATES`（生成服务运行时可在设置页直接点击重启生成服务）
- 重启管理进程后生效：`LISTEN_ADDR` 与 `PREVIEW_LISTEN_ADDR`
- 下次启动程序时生效：`AUTO_START`

退出程序：

- 桌面版关闭窗口后在系统托盘继续运行，从托盘菜单“退出”结束管理进程
- 命令行版在启动窗口按 `Ctrl+C` 或关闭窗口会退出整个管理进程；关闭浏览器标签页不会停止管理进程

### 命令

Windows 桌面版在命令行中运行以下命令时写作 `cmd /c start /wait aistudio2api.exe <参数>`，命令行等程序结束后返回。

`aistudio2api`：启动管理进程并打开管理页面，桌面版打开窗口，命令行版打开网页。

`aistudio2api -open-ui=false`：启动管理进程但不打开窗口或网页，桌面版只显示托盘图标。

`aistudio2api setup`：导入账户。

- 不带参数时扫描本机 Chrome 账户，`--email` 或 `--profile` 选择明确的 Chrome 账户
- `--locale`、`--timezone` 指定账户的语言与时区，省略时按出口 IP 的地理位置填写；时区写 IANA 名称（如 `Asia/Shanghai`），无效时直接报错
- 隔离登录：`aistudio2api setup --login`，需要图形界面；没有图形界面时启动服务，在管理页面的“浏览器登录”中登录。隔离登录按 `--proxy`、`PROXY` 中的第一个代理、系统代理的顺序选择出口，均为空时直连。
- 文件导入：`aistudio2api setup --storage-state <file>`
- Cookie 导入：`aistudio2api setup --cookie-file <file>`、`aistudio2api setup --cookie "<Cookie 请求头>"` 或 `aistudio2api setup --cdp <调试地址>`
  - 账户邮箱按 Cookie 识别，`--cdp` 导入的账户沿用该浏览器的语言与时区
  - Cookie 来自同时登录多个 Google 账户的浏览器时，以 `--authuser N` 选择官网地址 `/u/N/` 中第 N 个账户

`aistudio2api setup --remote https://<远程实例>`：向远程实例添加账户。

- 在远程实例的账户页点击“远程添加”，对话框给出完整命令，一键复制后在能登录 Google 的电脑上运行：Windows 为 `cmd /c start /wait aistudio2api.exe setup --remote <地址> --token <令牌>`，其他系统为 `./aistudio2api setup --remote <地址> --token <令牌>`
- 账户来源可选“该电脑 Chrome 中的账户”或“在新窗口登录”（命令带 `--login`）
- 省略 `--token` 时运行后从标准输入读取令牌
- 对话框打开期间沿用仍有效的令牌，令牌到期时自动换新；点击“换一个令牌”立即换新，旧令牌随即失效
- 从该电脑 Chrome 导入的账户只能由这台电脑续签：命令上传这类账户后留在前台，立即并每 100 分钟向远程实例发送它们的新会话，失败时 5 分钟后重试；远程实例已删除账户或续签凭据失效时停止为该账户续签
- 保持该窗口打开；重启电脑后运行 `aistudio2api setup --remote <地址> --renew` 恢复续签

## API 使用

### OpenAI 兼容接口

服务启动后，可以直接使用 OpenAI Chat Completions：

```bash
curl http://127.0.0.1:2048/v1/chat/completions \
  -H "Authorization: Bearer 123" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gemini-3.8-flash",
    "messages": [{"role": "user", "content": "Hello, world!"}],
    "stream": true
  }'
```

### 客户端配置示例

| 协议 | Base URL | API key |
| --- | --- | --- |
| OpenAI Chat / Responses | `http://127.0.0.1:2048/v1` | `.env` 中的 `PROXY_API_KEY` |
| Anthropic Messages | `http://127.0.0.1:2048` | `.env` 中的 `PROXY_API_KEY` |
| Gemini | `http://127.0.0.1:2048` | `.env` 中的 `PROXY_API_KEY` |

模型名称从 `GET /v1/models` 或 `GET /v1beta/models` 读取。

- `PROXY_API_KEY` 为空时，浏览器中只有本机页面可以直接调用接口；网页版客户端和部分桌面客户端需要设置 `PROXY_API_KEY`
- 多个 key 用逗号分隔，任一 key 都可调用；设置页可为每个 key 勾选处理其请求的账户
- 请求带 `X-AIStudio-Account: <账户>` 请求头时只由该账户处理，账户填账户页显示的邮箱；该账户出错时直接返回它的错误，不换到其他账户

以 Cherry Studio 为例：

1. 打开 Cherry Studio 设置
2. 新增 OpenAI 兼容提供商
3. API 主机地址填写 `http://127.0.0.1:2048/v1`
4. API 密钥填写 `.env` 中的 `PROXY_API_KEY`
5. 从 `/v1/models` 获取模型，或手动添加 `gemini-3.8-flash`、`gemini-3.5-flash-lite`

[Claude Code](https://github.com/anthropics/claude-code) 使用 Anthropic 接口，子 Agent 按 fable、opus、sonnet、haiku 档位选择模型，以下变量把它们映射到 AI Studio 模型；WebSearch 由 Google Search 执行：

```powershell
$env:ANTHROPIC_BASE_URL = "http://127.0.0.1:2048"
$env:ANTHROPIC_API_KEY = "<PROXY_API_KEY>"
$env:ANTHROPIC_MODEL = "gemini-3.8-flash"
$env:ANTHROPIC_DEFAULT_FABLE_MODEL = "gemini-4-neon"
$env:ANTHROPIC_DEFAULT_OPUS_MODEL = "gemini-3.1-pro-preview"
$env:ANTHROPIC_DEFAULT_SONNET_MODEL = "gemini-3.8-flash"
$env:ANTHROPIC_DEFAULT_HAIKU_MODEL = "gemini-3.5-flash-lite"
```

[Codex](https://github.com/openai/codex) 使用 Responses 接口，在 `~/.codex/config.toml` 中添加 provider，并把 `PROXY_API_KEY` 写入 `AISTUDIO2API_KEY` 环境变量；Codex 的 `web_search` 工具由 Google Search 执行：

```toml
model = "gemini-3.8-flash"
model_provider = "aistudio"

[model_providers.aistudio]
name = "AIStudio2API"
base_url = "http://127.0.0.1:2048/v1"
env_key = "AISTUDIO2API_KEY"
wire_api = "responses"
```

[omp](https://github.com/can1357/oh-my-pi) 的 `web_search` 工具使用 `web` 角色的模型搜索。在 omp 的 `models.yml` 中添加指向本服务的 Gemini provider（`apiKey` 为保存 `PROXY_API_KEY` 的环境变量名），并在 `config.yml` 中把 `web` 角色设为该模型：

```yaml
# models.yml
providers:
  aistudio-gemini:
    baseUrl: http://127.0.0.1:2048/v1beta
    api: google-generative-ai
    apiKey: AISTUDIO2API_KEY
    models:
      - id: gemini-3.8-flash
```

```yaml
# config.yml
modelRoles:
  web: aistudio-gemini/gemini-3.8-flash
```

[Antigravity CLI](https://github.com/google-antigravity/antigravity-cli)（`agy`）使用 Gemini 接口。在 `~/.gemini/antigravity-cli/settings.json` 中写入 `{"modelProvider": "gemini"}`，设置以下环境变量后运行 `agy`，模型在 agy 中用 `/model` 选择：

```powershell
$env:GEMINI_API_KEY = "<PROXY_API_KEY>"
$env:GOOGLE_GEMINI_BASE_URL = "http://127.0.0.1:2048"
agy
```

主要端点：

| 能力 | 端点 |
| --- | --- |
| 模型 | `GET /v1/models`、`GET /v1/models/{model}`、`GET /v1beta/models`、`GET /v1beta/models/{model}` |
| OpenAI&nbsp;Chat | `POST /v1/chat/completions` |
| OpenAI&nbsp;Responses | `POST /v1/responses`、`POST /v1/responses/input_tokens`、`POST /v1/responses/compact`、`GET`/`DELETE /v1/responses/{id}`、`GET /v1/responses/{id}/input_items`、`POST /v1/responses/{id}/cancel` |
| Files | `POST /v1/files`、`GET /v1/files`、`GET /v1/files/{id}`、`GET /v1/files/{id}/content`、`DELETE /v1/files/{id}`（OpenAI 与 Anthropic 格式）；`POST /upload/v1beta/files`、`GET /v1beta/files`、`GET`/`DELETE /v1beta/files/{id}` |
| Anthropic | `POST /v1/messages`、`POST /v1/messages/count_tokens` |
| Gemini | `POST /v1beta/models/{model}:generateContent`、`:streamGenerateContent`、`:countTokens`；`POST`/`GET /v1beta/cachedContents`、`GET`/`PATCH`/`DELETE /v1beta/cachedContents/{id}` |
| Embeddings | `POST /v1/embeddings`、`POST /v1beta/models/{model}:embedContent`、`:batchEmbedContents` |
| 图片 | `POST /v1/images/generations`、`POST /v1/images/edits`、Imagen `POST /v1beta/models/{model}:predict` |
| 语音 | `POST /v1/audio/speech`；声音 `GET`/`POST /v1beta/voices`、`GET`/`DELETE /v1beta/voices/{id}` |
| 转录与翻译 | `POST /v1/audio/transcriptions`、`POST /v1/audio/translations` |
| 音乐 | 各生成端点与 `POST /v1/audio/speech` |
| 视频 | `POST /v1/videos`、`GET /v1/videos`、`GET`/`DELETE /v1/videos/{id}`、`GET /v1/videos/{id}/content` |
| Gemini&nbsp;视频 | `POST /v1beta/models/{model}:predictLongRunning`、`GET /v1beta/operations/{id}` |
| Live | `GET /v1/live` |
| Robotics | `GET /v1/robotics/stream` |
| Gemini&nbsp;Live | `GET /ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent` |
| Live&nbsp;Interactions | `POST /v1beta/interactions`、`POST /v1beta/interactions/{id}/auth_tokens`、`DELETE /v1beta/interactions/{id}/auth_tokens/{token}`、`GET /v1beta/interactions/live` |

- `/v1/live` 提供实时对话、实时翻译、实时转录与实时音乐
- Gemini Live 与 Live Interactions 供 Google Gen AI SDK 连接；Gemini Live 的 `v1alpha` 与 `v1` 路径同样可用
- Live Interactions 用于 `gemini-live-1` 与 `gemini-live-duplex-1`，创建时带 `store: false`，`/v1beta/interactions/live` 为 WebSocket

Gemini 的 `/v1beta` 路径在 `/v1` 下同样可用，Google Gen AI SDK 3.x 默认使用 `/v1`。`/v1/models` 与 `/v1/files` 的请求带 `x-goog-api-key` 请求头或 `key` 参数且不带 `Authorization` 时按 Gemini 格式返回，其余按 OpenAI 格式返回。

四套生成接口均可按各自协议字段启用 Search、Image Search、URL Context、Code Execution 和 Maps。Files、Transcribe、Live、Robotics 的请求与事件格式见 [Google AI Studio 协议规范](docs/protocol.md)。

生成请求中的内联附件：

- 优先上传到生成账户的 Drive，之后带相同附件的请求优先发往已上传该附件的账户并直接引用已上传的文件，闲置 1 小时后删除
- 账户未授予 Drive 权限或存储配额不足时保持内联数据发送
- 图片、音频、视频、PDF 等输入需要所选模型支持
- 重复使用的附件可通过 Files 接口上传一次并复用文件 ID

附件字段与编码：

- Gemini 附件与视频图片输入支持 `inlineData` / `inline_data`、`fileData` / `file_data`、`mimeType` / `mime_type` 和 `fileUri` / `file_uri`
- 媒体 Base64 数据支持标准与 URL-safe 字母表、带填充与无填充形式，以及 `data:<MIME>;base64,` 前缀；OpenAI 助手历史中的 Markdown 图片同样支持 URL-safe Base64 和 CR/LF 换行
- 内联 GIF、视频表单上传和经 Files API 上传的 GIF 均取首帧、保持原尺寸画在白底上并编码为质量 92 的 JPEG

### TTS 语音生成

TalkifyTTS 与新版 Google Gen AI SDK 可连接 `http://127.0.0.1:2048/v1beta/interactions`，稳定版入口为 `/v1/interactions`。请求使用 `x-goog-api-key`，支持 `gemini-3.8-flash-tts` 与 `gemini-3.8-flash-lite-tts`：

```python
from google import genai

client = genai.Client(api_key="123", http_options={"base_url": "http://127.0.0.1:2048"})
stream = client.interactions.create(
    model="gemini-3.8-flash-tts",
    input="Hello, this is a test.",
    response_format={"type": "audio"},
    generation_config={"speech_config": [{"voice": "Kore"}]},
    stream=True,
)
for event in stream:
    if event.event_type == "step.delta" and event.delta.type == "audio":
        print(event.delta.data)
```

流式音频默认为 Base64 编码的 24 kHz、16-bit 小端、单声道 PCM；非流式默认为完整 WAV，通过 `interaction.output_audio.data` 读取。`response_format.mime_type` 可显式选择 `audio/l16` 或 `audio/wav`。风格与多说话人输入见 [Interactions 协议](docs/protocol.md#gemini-interactions)。

```bash
curl http://127.0.0.1:2048/v1/audio/speech \
  -H "Authorization: Bearer 123" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gemini-3.8-flash-tts",
    "input": "Hello, this is a test.",
    "voice": "Kore",
    "response_format": "wav"
  }' \
  --output speech.wav
```

多说话人语音可以通过 Gemini `generateContent` 的 `multiSpeakerVoiceConfig` 配置。

```bash
curl http://127.0.0.1:2048/v1beta/models/gemini-2.5-flash-preview-tts:generateContent \
  -H "x-goog-api-key: 123" \
  -H "Content-Type: application/json" \
  -d '{
    "contents": [{"parts": [{"text": "Joe: How are you?\nJane: I am fine, thanks!"}]}],
    "generationConfig": {
      "responseModalities": ["AUDIO"],
      "speechConfig": {
        "multiSpeakerVoiceConfig": {
          "speakerVoiceConfigs": [
            {"speaker": "Joe", "voiceConfig": {"prebuiltVoiceConfig": {"voiceName": "Kore"}}},
            {"speaker": "Jane", "voiceConfig": {"prebuiltVoiceConfig": {"voiceName": "Puck"}}}
          ]
        }
      }
    }
  }' --output speech.json
```

- 可用语音由实时模型目录中的 `capability_options.voices` 返回
- `gemini-3.8-flash-tts` 等带 `speech_metadata` 能力的模型同样接受上面的 `说话人: 台词` 写法，也可以为每个文本 part 设置 `speechMetadata.speaker` 与 `speechMetadata.style`，并用 `multiSpeakerVoiceConfig.mode` 选择 `VERBATIM` 或 `CONVERSATIONAL`
- OpenAI `instructions` 在这些模型上作为语音风格
- 自定义声音（Voice Design）：`POST /v1beta/voices` 以 `{"voice":{"type":"prompted","display_name":"Old Sailor","prompted":{"input":"<声音描述>"}}}` 创建，返回 `voice_...` ID 与试听音频，之后在任一协议的声音参数中填这个 ID；服务按描述挑选最接近的预置音色，生成时把描述作为风格提示。API 试用页的语音页「新建声音」提供同样的流程，并提供改写描述、以已有声音为基础改编（Remix）与录音复刻（Voice Replication）

### 图片生成 (Nano Banana)

```bash
curl http://127.0.0.1:2048/v1/images/generations \
  -H "Authorization: Bearer 123" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gemini-nano-banana-2.1",
    "prompt": "A cute cat wearing a tiny hat",
    "n": 1,
    "size": "1024x1024"
  }'
```

- `size` 为输出图片的宽高，例如 `768x512` 或 `2560x1440`：支持自定义像素尺寸的模型在宽高均为 64 倍数（256–4096）且未被更高 `quality` 覆盖时直传该尺寸，其余情况按最接近的宽高比与能覆盖该尺寸的分辨率生成后缩放
- `size` 为 `auto` 或省略时，`quality` 的 `low`、`medium`、`high` 分别按 1K、2K、4K 生成；两者都省略时按模型的默认分辨率生成（Nano Banana 3 为 2K）
- `background` 取 `auto`、`opaque` 或 `transparent`，用于 Nano Banana 3 这类支持指定背景的模型；透明背景配合 `png` 或 `webp` 输出
- `output_format` 取 `png`（默认）、`jpeg`、`webp`、`gif`（支持 `frame_count`、`frame_duration_ms` 合成多帧动图，省略 `size` 与 `quality` 时默认取 `1K`，仅返回单张图时输出单帧 GIF）或 `svg`（分层 SVG 矢量图），`complexity` 控制规划思考档位
- `/v1/images/edits` 与 Responses 的 `image_generation` 工具使用同样的字段，Gemini 原生接口使用 `imageConfig`（`aspectRatio`、`imageSize`、`background`、`task`、`imageOutputOptions`）与 `responseFormat.image.mimeType`（`IMAGE_JPEG`、`IMAGE_PNG`）

### 视频生成

```bash
curl http://127.0.0.1:2048/v1/videos \
  -H "Authorization: Bearer 123" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gemini-omni-1.2-flash",
    "prompt": "A drone flying over a forest"
  }'
```

创建任务后通过 `GET /v1/videos/{id}` 查询状态，通过 `GET /v1/videos/{id}/content` 下载结果；`gemini-omni-1.2-flash` 等能输出视频的 Omni 模型同样经 `:predictLongRunning` 创建任务。

### 决策 (Gemini Decision)

```bash
curl http://127.0.0.1:2048/v1beta/decisions \
  -H "x-goog-api-key: 123" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gemini-decision-1",
    "input": "I was charged twice for my order.",
    "questions": {
      "is_refund": {"type": "noul", "instructions": "Is the customer asking for money back?"},
      "department": {
        "type": "choice",
        "instructions": "Which department should handle this request?",
        "criteria": {"billing": "Payments and refunds.", "shipping": "Delivery and tracking.", "other": ""}
      }
    }
  }'
```

- `questions` 的键由调用方命名，回答按同样的键返回，每个回答都带 `confidence`
- `noul`：返回为真的概率 `noul`，`criteria` 可写 `true_description` 与 `false_description`
- `choice`：`criteria` 为选项 ID 到说明，返回 `choice` 与各选项的 `probabilities`
- `score`：`criteria` 为从低到高的等级说明，返回期望等级 `score`、各等级的 `probabilities` 与 `legend`
- `input` 接受字符串或 Interactions 内容块，图片、音频、视频与 PDF 以 `data`（Base64）或 `uri`（HTTPS 链接或本服务 Files API 的文件）给出并写明 `mime_type`，视频也可以是 YouTube 链接
- Google Gen AI SDK 以 `client.decisions.create` 调用

`gemini-decision-1` 在 AI Studio 官网中隐藏：官网 Playground 选这个模型时只显示示例应用，不能直接对话；本服务可以直接使用，每次使用在运行日志中提醒。

## 模型

模型目录会随 AI Studio 更新，客户端从 `/v1/models` 或 `/v1beta/models` 读取当前值。下表为目录中的常用模型，模型 ID 与上限以运行时结果为准：

| Model ID | 名称 | 类型 | 输入 | 输出 |
| --- | --- | --- | ---: | ---: |
| `gemini-4-hydrogen` | Gemini 4 Hydrogen | 文本 | 1048576 | 32768 |
| `gemini-4-carbon` | Gemini 4 Carbon | 文本 | 1048576 | 32768 |
| `gemini-4-neon` | Gemini 4 Neon | 文本 | 1048576 | 32768 |
| `gemini-3.8-flash` | Gemini 3.8 Flash | 文本 | 1048576 | 65536 |
| `gemini-3.5-flash-lite` | Gemini 3.5 Flash Lite | 文本 | 1048576 | 65536 |
| `gemma-4-31b-it` | Gemma 4 31B IT | 文本 | 262144 | 32768 |
| `gemini-omni-1.2-flash` | Gemini Omni 1.2 Flash | 文本与视频 | 131072 | 65536 |
| `deep-research-preview-04-2026` | Deep Research Preview | 深度研究 | 1048576 | 65536 |
| `deep-research-max-preview-04-2026` | Deep Research Max Preview | 深度研究 | 1048576 | 65536 |
| `gemini-decision-2` | Gemini Decision 2 | 决策 | 262144 | 1 |
| `gemini-decision-1` | Gemini Decision 1 | 决策 | 262144 | 1 |
| `gemini-nano-banana-2.1` | Nano Banana 2.1 | 图片 | 65536 | 65536 |
| `gemini-3.1-flash-lite-image` | Nano Banana 2 Lite | 图片 | 65536 | 65536 |
| `gemini-3-pro-image` | Nano Banana Pro | 图片 | 131072 | 32768 |
| `gemini-3.8-flash-tts` | Gemini 3.8 Flash TTS | 语音合成 | 8192 | 16384 |
| `gemini-3.8-flash-lite-tts` | Gemini 3.8 Flash Lite TTS | 语音合成 | 8192 | 16384 |
| `gemini-transcribe-1` | Gemini Transcribe 1 | 转录 | 1048576 | 262144 |
| `gemini-3.5-transcribe` | Gemini 3.5 Transcribe | 转录 | 98304 | 32768 |
| `lyria-4` | Lyria 4 | 音乐 | 1048576 | 65536 |
| `gemini-live-1` | Gemini Live 1 | 实时对话 | 131072 | 65536 |
| `gemini-live-duplex-1` | Gemini Live Duplex 1 | 实时对话 | 1048576 | 65536 |
| `gemini-3.8-live` | Gemini 3.8 Live | 实时对话 | 131072 | 65536 |
| `gemini-transcribe-live-1` | Gemini Transcribe Live 1 | 实时转录 | 32768 | 8192 |
| `gemini-3.5-live-translate-preview` | Gemini 3.5 Live Translate Preview | 实时翻译 | 16384 | 32768 |

目录中另有 `-latest` 别名、Robotics-ER、Gemini 3 系列与早期版本的图片、TTS、Live 与音乐模型，各文本与图片模型带 Google 搜索的 `-search` 变体，以及 Build 通道的 `-build` 模型。只对付费 API key 开放的模型（如 Genie 4，`genie-4`）本服务调用不了，管理端模型目录标注“仅限付费 API key”，公开目录不列出。

公开端点实现标准 `generateContent`、`countTokens`、`embedContent`、`batchEmbedContents`、`predictLongRunning` 和 `createDecision`（`/v1beta/decisions`）；`bidiGenerateContent` 模型经 `/v1/live` 或标准 Live 端点调用，`bidiGenerateMusic` 模型经 `/v1/live` 调用。

`/v1/models` 与 `/v1beta/models` 原样汇总各账户实时上游目录中本服务调用得了的模型；调度按目录明确提供的模型 ID、方法、能力字段和账户当前运行状态选择账户。

- 启用账户的订阅都不满足的模型（如只对 Google AI Ultra 开放的模型）同样列在目录中、不含 `channels`，调用时返回 403 并写明所需订阅
- Gemini 4 Hydrogen、Carbon、Neon 自动续写，每轮默认 32768、总上限 1048576，每轮上限可在设置里改
- 模型名可以带思考后缀，例如 `gemini-4-neon(low)`：括号内为 `none`、`minimal`、`low`、`medium`、`high`、`xhigh`、`extra_high`、`max`、`auto` 或思考预算 token 数，后缀优先于请求体中的思考参数
- 客户端写死的模型名可用 `MODEL_MAPPING` 映射到目录中的模型，例如 `MODEL_MAPPING=claude-haiku-5-5:gemini-3.8-flash`，别名以目标模型的字段列在模型目录中

## 项目架构

```text
AIStudio2API/
├── cmd/aistudio2api/        # 程序入口与 Windows 资源
├── internal/
│   ├── app/                 # 命令、管理监听、生成服务生命周期与调度
│   ├── config/              # .env 配置项的读取与校验
│   ├── setup/               # 账户导入和独立登录 CLI
│   ├── aistudio/            # AI Studio 协议、认证、模型与媒体
│   ├── api/                 # OpenAI、Responses、Anthropic 与 Gemini 适配
│   ├── waa/                 # SpiderMonkey WAA 运行时
│   ├── camoufoxnative/      # Camoufox BiDi、登录与 WAA Worker
│   ├── chromeauth/          # Windows Chrome 与 DBSC 导入
│   ├── proxydial/           # 全局与账户代理的拨号与转发
│   ├── sqlitedb/            # 本地 SQLite 数据库
│   ├── requestdb/           # 请求用量、汇总与正文账本
│   ├── promptdb/            # API 试用页对话存储
│   ├── pricing/             # 用量页费用估算
│   ├── i18n/                # 服务文案的界面语言翻译
│   ├── webui/               # 内嵌前端产物
│   └── desktop/             # 桌面窗口与系统托盘
├── web/                     # Vue 3 + TypeScript 前端
│   └── src/
│       ├── playground/      # API 试用页
│       ├── components/      # 管理页面组件
│       └── locales/         # 界面语言
├── docs/                    # 构建、开发、协议、日志与 WAA 文档
├── build/                   # 应用图标与各平台打包配置
├── .github/workflows/       # 检查、五平台构建与 Release 发布
├── .env.example             # 配置模板
├── Dockerfile               # Docker 镜像
├── docker-compose.yml       # Docker Compose 示例
├── go.mod                   # Go 模块与依赖
└── LICENSE
```

运行时在程序目录生成 `.env`、`auth/`（账户认证材料）与 `runtime/`（Camoufox、本地数据库、日志与媒体文件）。

## 配置说明

### 环境变量配置

复制并编辑环境配置文件：

```bash
cp .env.example .env
```

进程环境变量覆盖 `.env` 中的同名项，这些项在设置页中不可修改；在管理页面保存设置时 `.env` 只写入与默认值不同的项；取值无效的项按默认值运行，并在管理页面顶部与日志中列出。

| 变量 | 默认值 | 作用 |
| --- | --- | --- |
| `AISTUDIO_AUTH_STATES` | `auth` | 账户文件、目录或多个逗号分隔路径 |
| `LISTEN_ADDR` | `127.0.0.1:2048` | 管理页面与 API 监听地址 |
| `PREVIEW_LISTEN_ADDR` | `127.0.0.1:2050` | API 试用页 HTML 预览的监听地址，端口与 `LISTEN_ADDR` 不同 |
| `PROXY_API_KEY` | 空 | 公开 API key |
| `API_KEY_ACCOUNTS` | 空 | 各 key 可用的账户，每项写成 `key:账户\|账户`，未列出的 key 可用全部账户；也可在设置页按 key 勾选账户 |
| `AUTO_START` | `false` | 管理程序启动后自动启动生成服务 |
| `HIDE_DOCK_ICON` | `false` | macOS 桌面版只在菜单栏显示图标、不显示 Dock 图标，关闭窗口后服务继续运行 |
| `REQUEST_BODY_LOG` | `false` | 保存公开 API 请求与响应正文，各截断到 64 KiB，保留最近 1000 条 |
| `LOG_FILE` | `true` | 同时把服务日志写入 `runtime/logs/`，单文件 10 MB 轮转 |
| `LOG_MAX_TOTAL_MB` | `500` | 日志目录总量上限，超出时删除最旧的文件，不小于 20 |
| `ADMIN_AUTH_ENABLED` | `false` | 管理控制台账号密码登录开关 |
| `ADMIN_USERNAME` | `admin` | 管理员账号 |
| `ADMIN_PASSWORD` | 空 | 管理员密码，开启登录时必填 |
| `PROXY` | 空 | Chrome 导入、登录和账户默认使用的 HTTP、HTTPS 或 SOCKS5 代理，多个代理用逗号分隔组成代理池；留空时使用系统代理，系统代理更换后自动换用 |
| `INIT_TIMEOUT` | `2m` | 单账户 WAA 初始化超时 |
| `REQUEST_TIMEOUT` | `30m` | 上游连续没有数据的最长时间，从请求开始到首个数据同样计入；上游仍在输出的请求不受总时长限制 |
| `WARM_WORKER_LIMIT` | `10`，Camoufox 后端 `5` | 常驻预热账户数，`0` 为不预热、在首个请求到达时按需启动 Worker |
| `MAX_ACTIVE_WORKERS` | `20`，Camoufox 后端 `10` | 高峰期最多同时运行的 Worker 数 |
| `WARM_STARTUP_CONCURRENCY` | `5` | 预热与按需扩容时同时启动的 Camoufox Worker 数（预热本机准备并行，同一出口的页面导航逐个错开，不同出口并行）；`WAA_BACKEND=spidermonkey` 时不限制 |
| `PER_ACCOUNT_CONCURRENCY` | `2` | 单账号同时执行的请求数 |
| `ROUTING_STRATEGY` | `round-robin` | `round-robin` 按最久未用在可用账户间轮询（不因附件固定账户）。`neon-adaptive` 在轮询基础上为 Playground 的 Neon 启用自适应调度。`fill-first` 按顺序优先复用 |
| `ACCOUNT_ORDER` | 空 | `fill-first` 依次使用的账户，逗号分隔，未列出的账户排在后面并按 ID 排序；也可在设置页调整 |
| `MAX_ACCOUNT_SWITCHES` | `3` | 上游返回 403、5xx 等非额度错误时一个请求最多换几次账户重试，`0` 为不换号 |
| `ACCOUNT_SWITCH_INTERVAL` | `off` | 同一请求内前一个账户失败后，下一个账户向 Google 发出请求前从上次失败起等待的最短秒数；`off` 为不等待，正整数为秒数 |
| `MAX_QUOTA_SWITCHES` | `off` | 同一请求内因额度用尽（429）切换账户的次数上限；`off` 为不限制，依次尝试全部账户，`0` 为不换号，正整数为最多换号次数，超出后返回已试账户中最早恢复的那次 429 |
| `MAX_HIGH_DEMAND_SWITCHES` | `shared` | 上游返回 503（模型当前负载过高）后同一请求的换号次数上限，取值 `shared`、`0` 或正整数 |
| `UPSTREAM_CHANNELS` | `playground` | 生成请求使用的上游通道，`playground`、`build` 逗号分隔；`build` 为旧通道，上游已停用其生成 |
| `MODEL_MAPPING` | 空 | 客户端模型名到目录模型的映射，每项写成 `别名:模型 ID`，逗号分隔多项 |
| `MODEL_CHANNELS` | 空 | 限定模型只走一个通道，每项写成 `模型 ID:playground` 或 `模型 ID:build`；也可在“模型目录”的模型详情中选择 |
| `MODEL_ACCOUNTS` | 空 | 模型可用的账户，每项写成 `模型 ID:账户\|账户`，未列出的模型自动使用符合条件的账户。Neon 等付费模型自动选择已启用且具备权限的 Pro 或 Ultra 账户。可在“模型目录”的模型详情中勾选账户来缩小范围 |
| `MODEL_GROUPS` | 空 | 模型组，每项写成 `组名:模型 ID\|模型 ID`，逗号分隔多项；以组名请求时按顺序使用第一个可用的模型，组名列在 `/v1/models` 中 |
| `HIDE_MODELS` | 空 | 不在 API 中显示的模型 ID，逗号分隔；这些模型不出现在 `/v1/models`，请求时返回模型已在设置中隐藏的错误；也可在“模型目录”中逐个切换 |
| `GENERATE_CONTENT_ACCOUNTS` | 空 | 被 Google 迁到任务接口的模型在这些账户上改用 GenerateContent 发送，账户 ID 逗号分隔；请求方式与官网不同，可能触发 Google 风控 |
| `BUILD_NATIVE_NONSTREAM` | `true` | 启用 Build 通道时非流式请求优先使用 Build 原生单次调用；不可用时回退流式并记录原因 |
| `BUILD_CHAT_MODELS` | `true` | 提供 `-build` 对话模型；关闭时这些模型不出现在 `/v1/models`，请求时返回已在设置中关闭的错误 |
| `BUILD_CHAT_PROTOCOL` | `auto` | `-build` 对话模型使用的上游协议，取值 `auto`、`agency` 或 `legacy` |
| `BUILD_CHAT_ACCOUNTS` | 空 | 专用于 `-build` 对话模型的账户，账户 ID 逗号分隔；`-build` 模型只用这些账户，其余模型不再使用它们；留空时全部账户共用 |
| `NONSTREAM_KEEPALIVE` | `true` | 非流式请求等待结果超过 10 秒时先返回 200 并定时写出换行保持连接 |
| `FAKE_STREAM` | `false` | 流式请求先按非流式取得完整结果再按流式格式输出，中途失败时换号重发，等待期间照常发送心跳 |
| `OUTPUT_CONTINUATION_STEP` | `32768` | 自动续写模型每轮最多输出的 token 数，1 到 1048576，默认与官网相同 |
| `YOUTUBE_LINKS` | `false` | 用户消息文本中的 YouTube 链接作为视频发送给模型，并从文本中移除 |
| `FILE_SHARING` | `false` | 允许把上传的文件与生成的视频设为“知道链接的任何人可查看” |
| `FILE_SHARING_UPLOADS` | `true` | `FILE_SHARING=true` 时没有指定 `share` 的上传也分享 |
| `FILE_SHARING_VIDEOS` | `true` | `FILE_SHARING=true` 时没有指定 `share` 的视频任务也分享结果视频 |
| `STRIP_THOUGHT_SIGNATURES` | `false` | 发往上游前去掉对话历史中的思考签名 |
| `SEARCH_MODEL_ALIASES` | `true` | 提供支持搜索的模型的 `-search` 型号，使用该型号时启用 Google 搜索，每个请求计入账户的每日搜索次数 |
| `DISCOVER_HIDDEN_MODELS` | `false` | 同步账户模型目录时找出 AI Studio 官网尚未公开的模型并加入目录 |
| `GOOGLE_SEARCH` | `false` | 为 OpenAI、Anthropic、Gemini 与 Interactions 的生成请求启用 Google 搜索，包含普通型号与携带函数工具的请求；Google 按账户限制每天的搜索次数（常见为 100 次），启用后每个请求都算一次，模型没有实际搜索也算 |
| `CONTINUATION_REWRITE` | `true` | 以 assistant 消息结尾的请求在不支持原生续写的模型上改写为续写请求；关闭时所有模型原样发送，上游拒绝时返回其错误 |
| `CONTINUATION_PROMPT` | 内置英文续写句 | 改写时与末尾 assistant 消息一起写入系统指令的提示词；设为空时末尾 assistant 消息改作 user 消息发送 |
| `REPLY_TOOL` | `false` | 仅限角色扮演场景：声明内部 `final` 工具让模型一次性交付完整正文以减轻流式截断，思考照常实时输出 |
| `THINKING_GUARD` | `false` | 角色扮演场景思考防拦截，降低思考阶段触发上游过滤截断的概率 |
| `SILLYTAVERN_API_KEYS` | 空 | `REPLY_TOOL`、`THINKING_GUARD` 与 `USER_MESSAGE_REWRITE` 只作用于使用这些本地 API key 的请求，逗号分隔；为空时作用于全部请求 |
| `USER_MESSAGE_REWRITE` | `off` | 发送前将用户消息中的中文改写为繁体中文或火星文，取值 `off`、`traditional` 或 `martian` |
| `FIRST_EVENT_HEDGE` | `off` | 原请求迟迟没有首字时用空闲账户发起一个备用请求，取值 `off`、`auto` 或等待秒数 |
| `FIRST_EVENT_HEDGE_MODELS` | 空 | 发起备用请求的模型 ID，逗号分隔，留空时为可自动续写的模型 |
| `NEON_HEDGE_ENABLED` | `true` | 允许在全局备用开关和模型范围内为 Neon 发起备用，实际发出会额外占用额度 |
| `NEON_HEDGE_SECONDS` | `30` | Neon 自适应轮询时，Playground 自动备用等待的整数秒数（1 到 86400） |
| `FIRST_EVENT_TIMEOUT` | `off` | 单次尝试从取得账户起等待首个上游事件的最长时间，到时取消并换号，取值 `off` 或正整数秒 |
| `WAA_BACKEND` | `spidermonkey` | WAA 运行的位置，`spidermonkey` 或 `camoufox` |
| `CAMOUFOX_HEADED` | `false` | 仅 `WAA_BACKEND=camoufox` 时生效：`true` 以可见浏览器窗口启动 Worker，便于实时查看页面与排查问题；无图形界面（如无 `DISPLAY` 的 Linux 或 Docker）时记录原因并按无头运行 |
| `CAMOUFOX_BROWSER_MODE` | `isolated` | 仅 `WAA_BACKEND=camoufox` 时生效：`isolated` 每个账户一个浏览器（默认）；`shared` 多个账户共用一个浏览器（3 个以上账户内存与启动更省，多个请求同时进行时响应更慢）；两种方式都可开启有头模式 |
| `CAMOUFOX_PATH` | 空 | 自定义 Camoufox 可执行文件本体或安装目录（留空使用托管下载目录）；与 `CAMOUFOX_VERSION` 同时填写时以路径为准，停止再启动生成服务后生效 |
| `CAMOUFOX_VERSION` | 空 | 指定自动下载的 `Mag1cFall/camoufox` 浏览器 Release 标签（下载到 `runtime/camoufox-versions/<版本>/`，留空使用内置版本）；停止再启动生成服务后生效 |
| `MEDIA_OUTPUT` | `inline` | Chat Completions 与 Messages 正文中生成图片与音频的引用方式，`inline` 或 `url` |
| `MEDIA_BASE_URL` | 空 | 媒体 URL 使用的服务地址，例如 `https://ai.example.com`；留空时使用每个请求访问的地址，经反向代理时跟随 `X-Forwarded-Proto` 与 `X-Forwarded-Prefix` |

补充说明：

- `PREVIEW_LISTEN_ADDR`：无法监听时改用同一主机上的空闲端口；页面以当前访问的主机名加实际端口打开预览
- `AUTO_START`：网络等原因启动失败时按 5 秒起、翻倍至 5 分钟的间隔重试，手动启动或停止后不再重试
- `MAX_ACCOUNT_SWITCHES`：登录失效与额度用尽不计入；额度用尽的换号次数由 `MAX_QUOTA_SWITCHES` 单独控制（默认不限）
- `ACCOUNT_SWITCH_INTERVAL`：切往冷备账户时先等满间隔再启动 Worker，就绪后直接发送，不重复等待；等待期间客户端断开即结束
- `MAX_HIGH_DEMAND_SWITCHES`：`shared` 与 `MAX_ACCOUNT_SWITCHES` 共用次数，`0` 为不换号、直接返回 503，正整数为单独计数的最多换号次数
- `NONSTREAM_KEEPALIVE`：返回 200 后每 10 秒写出一个换行直到写出 JSON 正文，经 Cloudflare 等反向代理时连接不会因长时间无数据断开；此后才出现的错误以协议错误正文返回
- `FILE_SHARING`：分享的文件与视频在结果中带 `drive_link`（Gemini 为 `driveLink`）预览链接；请求以 `share=true/false` 指定单个上传或视频任务是否分享
- `STRIP_THOUGHT_SIGNATURES`：函数调用带 `skip_thought_signature_validator`；之前各轮的思考内容不随签名发给模型，长对话的输入 token 较少
- `GENERATE_CONTENT_ACCOUNTS`：Google 已把部分账户的 `gemini-4` 等模型迁到任务接口，官网对这些账户改发 `CreateInteraction` 后台任务，服务默认与官网一致；设置页“运行与通道”标出被迁移的账户，尚未被迁移的账户也可以预先选中
- `BUILD_CHAT_PROTOCOL`：`auto` 与官网对该账户的做法一致，`agency` 固定为新协议，`legacy` 固定为旧协议，见 [Build 通道](docs/build.md)
- `DISCOVER_HIDDEN_MODELS`：
  - 在同步账户模型目录时探测：启动、每 24 小时与账户页“刷新全部”
  - 确认账户能用的模型加入目录，可直接用于各协议请求并列在 `/v1/models` 中，“模型目录”页标为“官网隐藏”
  - 官网公开后改用官网的模型信息；关闭后立即从目录中移除，开启后在后台自动探测
- `THINKING_GUARD`：引导模型在内部思考中保持简洁抽象、不复述敏感词，并把思考强度上限收敛到低档
- `USER_MESSAGE_REWRITE`：不改模型历史回答，并在系统指令中要求模型默认以简体中文回复
- `FIRST_EVENT_HEDGE`：
  - 备用请求优先用其他账户，没有时用原账户的空闲槽位；先出首字的一方继续，另一方取消
  - 备用请求同样计入账户额度
  - `auto` 按各模型与通道近 24 小时首字等待的 p95，通常至少需要 20 条样本
  - 在「服务配置 → 容量 → 账户选择策略」选择 Neon 自适应轮询（`ROUTING_STRATEGY=neon-adaptive`），临时降低慢账户在 Playground 的优先级。其他模型照常轮询。
  - 设置 `FIRST_EVENT_HEDGE=auto` 和 `FIRST_EVENT_HEDGE_MODELS=gemini-4-neon` 可只为 Neon 启用备用请求。在「运行与通道」调整等待时间，默认 30 秒。慢账户记录和 p95 不会缩短这段等待。全局自定义秒数优先生效。关闭 Neon 备用请求后仍会降低慢账户优先级。
  - 正整数为等待秒数，设置页选自定义时填入请求最多的模型的近期 p95
- `FIRST_EVENT_TIMEOUT`：
  - 每次尝试从取得账户起独立计时，收到首个语义事件即停止；到时取消这次尝试并换号，计入 `MAX_ACCOUNT_SWITCHES`、不冷却账户，没有可换账户时返回 504
  - 与 `FIRST_EVENT_HEDGE` 同开时原请求与备用请求各自计时，建议大于对冲等待秒数；排除后台请求与 agent 后台任务，慢思考请求的首字可能需要几分钟
- `WAA_BACKEND`：
  - `spidermonkey` 在服务进程内的 SpiderMonkey 中运行 WAA，不下载也不启动 Camoufox；`camoufox` 在 Camoufox 页面运行 WAA
- `MEDIA_OUTPUT`：
  - `inline` 以 data URI 内联
  - `url` 按内容命名保存到 `runtime/media/`，以本服务的 `/media/<文件名>` URL 引用，该路径不校验 API key；目录总量超过 1 GB 时从最久未使用的文件开始删除

服务启动时载入 `AISTUDIO_AUTH_STATES` 中的全部账户，容量由四项控制，在管理页面保存后立即作用于后续调度：

- `WARM_WORKER_LIMIT`：常驻预热规模，`0` 为按需启动，调高时补足预热
- `MAX_ACTIVE_WORKERS`：峰值 Worker 上限，调低时关闭多出的空闲 Worker
- `WARM_STARTUP_CONCURRENCY`：同时冷启动的 Camoufox Worker 数
- `PER_ACCOUNT_CONCURRENCY`：单账户请求槽位

### 端口配置

管理控制台默认通过本机回环地址免密访问。远程管理时：

- 设置 `ADMIN_AUTH_ENABLED=true`、管理员账号和密码后通过独立 `/login` 页面登录（在设置页保存后立即生效，并为当前浏览器自动保持登录）
- 登录会话有效期为 12 小时；勾选“30 天内保持登录”时为 30 天，程序重启后仍有效
- 支持退出登录，管理员共享同一个账户池、配置与日志

公开 API 使用独立的 `PROXY_API_KEY`。

反向代理使用 HTTPS，并保留原始 `Host`、设置 `X-Forwarded-Proto: https`。管理页“服务配置”可调整登录开关及凭据，保存后立即生效（关闭登录仅限本机访问操作）。管理登录关闭时管理页面只接受本机直接访问，带 `X-Forwarded-For`、`X-Real-IP` 或 `Forwarded` 头的转发请求会被拒绝；不加这些头并把 `Host` 改写为本机地址的反向代理（nginx `proxy_pass` 的默认配置）与本机访问无法区分，这样部署时开启管理登录。

也可以放在子目录下，与其他站点共用一个域名。例如用 nginx 放到 `https://example.com/ais/`，管理页面从该地址打开，客户端的 Base URL 也带上子目录（`https://example.com/ais/v1`）：

```nginx
location /ais/ {
    proxy_pass http://127.0.0.1:2048/;
    proxy_http_version 1.1;
    proxy_set_header Host $http_host;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection "upgrade";
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto https;
    proxy_set_header X-Forwarded-Prefix /ais;
    proxy_read_timeout 1h;
    client_max_body_size 0;
}
```

- `proxy_pass` 末尾的 `/` 让 nginx 转发时去掉子目录
- `X-Forwarded-Prefix` 写子目录本身。返回给客户端的地址据此带上子目录，包括 Gemini SDK 上传文件的地址、视频下载地址与媒体 URL
- `Upgrade` 与 `Connection` 用于 Live 与页内登录窗口，`client_max_body_size` 放开附件大小（nginx 默认 1 MB）
- 同一域名可以放多个实例，登录与界面设置各自独立

API 试用页的 HTML 预览运行在 `PREVIEW_LISTEN_ADDR` 提供的独立来源，页面以当前访问的主机名加该端口打开预览：

- 从其他电脑访问时，`PREVIEW_LISTEN_ADDR` 与 `LISTEN_ADDR` 一样监听可访问的地址
- 经反向代理访问时，在同一主机名的同一端口号上再代理到 `PREVIEW_LISTEN_ADDR`，例如管理页面为 `https://ai.example.com` 时，代理 `https://ai.example.com:2050` 到本机 `2050`

- **管理页面与 API**: 默认端口 `2048`
- **HTML 预览**: 默认端口 `2050`
- **Camoufox**: 由程序动态分配本机端口

## 高级功能

### 筛选请求记录

在「用量 → 请求记录」输入邮箱、模型名、模型组、请求 ID 或错误的一部分，也可用账户和模型菜单精确多选。条件可叠加，适用于当前统计范围内的全部分页和 CSV 导出，上方图表保持原筛选范围。

### 代理配置

支持通过 HTTP、HTTPS 或 SOCKS5 代理访问 AI Studio，代理需要认证时在 URL 中填写账号密码，例如 `socks5://user:password@host:1080`：

1. 在“服务配置 → 网络”添加代理，或按行、逗号批量导入。支持完整 URL、`主机:端口` 和 `主机:端口:用户名:密码`。保存前可检查重复项、无效项和受影响的账户。清空代理池后优先使用 `HTTPS_PROXY`，其次是 Windows 或 macOS 系统代理，无代理时直连
2. 首个代理是默认出口。按地址、协议或账户搜索，展开账户数可查看各账户的分配方式
   - 自动分配优先使用绑定账户最少的可用代理，分配结果随账户状态保存。代理连续出现 3 次网络错误或定时检测失败时，自动分配的账户可转到其他可用代理
   - 选择一个或多个已保存的代理进行检测，查看到 AI Studio 的隧道建立时间。手动检测保留当前绑定
3. 在代理行点“＋”指定一个或多个账户。展开账户列表，点“更换代理”选择新出口或恢复自动分配。确认后立即更新账户，代理池草稿单独保存。固定代理优先于自动分配，移出代理池后仍会使用该地址。也可以在“账户”页选择已保存的代理或填写自定义地址
4. 账户代理同时用于登录、WAA 与业务请求
5. 带账号密码的代理由程序在本机回环地址提供无认证 SOCKS5 中转供 Camoufox 使用，账号密码不写入浏览器 profile；中转运行期间，本机其他进程也能经它使用该代理

### 账户管理

“账户”页面的“添加账户”提供以下方式：

| 方式 | 账户来源 | 说明 |
| --- | --- | --- |
| 从 Chrome 导入 | 本机 Chrome 中已登录的账户 | 可多选，Windows 可用 |
| 粘贴 Cookie | Cookie 扩展导出的 JSON、请求头中的 Cookie 一行或 Netscape cookies.txt | 自动识别其中登录的账户邮箱 |
| 从指纹浏览器导入 | 本机指纹浏览器、Chromium 与 Firefox 中已登录 AI Studio 的窗口 | 浏览器需开启远程调试，Chromium 走 CDP，Firefox 内核走 WebDriver BiDi |
| 浏览器登录 | 独立的 Camoufox 窗口 | 登录后自动识别邮箱并授权 Google Drive |
| 远程添加 | 另一台能登录 Google 的电脑 | 见 [命令](#命令) 的 `setup --remote` |

添加过程：

- 账户代理、语言区域与时区在对话框的“更多设置”中填写；语言区域与时区留空时按出口 IP 的地理位置填写，查不到出口位置时用本机的语言区域与时区
- 添加与重新登录在服务端的任务中运行：提交后即可离开对话框，账户页上方逐个显示当前步骤、已用时间、结果与失败原因，关闭或刷新管理页面后任务继续
- 账户保存到 `.env` 中 `AISTUDIO_AUTH_STATES` 指向的目录，保存后立即出现在列表中，模型数与权益在后台读取完成后显示
- Edge、Brave 等日常使用的浏览器用 Cookie 扩展（如 Cookie-Editor）在 aistudio.google.com 导出后粘贴，或选择 Cookie 文件
- 账户列表上方列出每个出口 IP 与经它访问 Google 的账户数，多个账户共用的出口 IP 以黄色标出，查询失败的出口以红色标出、悬停显示原因

浏览器登录：

- 在本机打开可见的 Camoufox 窗口；Google 要求验证身份时，在该窗口或手机上确认
- 服务器没有图形界面，或从其他电脑、经反向代理打开管理页面时，“浏览器登录”与“重新登录”的 Camoufox 在服务器上无头运行，画面显示在管理页面的全屏登录窗口中，在其中点击、输入与粘贴，点“取消”结束登录
- 页内登录窗口可以隐藏，之后从任务行再次打开；经反向代理访问时需要转发 `/api/login-view/` 的 WebSocket

账户操作随状态显示，点击账户行的状态可把账户改为“就绪”或“已停用”：

| 账户状态 | 可用操作 |
| --- | --- |
| `ready` | 编辑、停用、立即刷新、删除 |
| `disabled` | 编辑、改为就绪、删除 |
| `cooldown` | 编辑、改为就绪、停用、立即刷新、删除 |
| `auth_required` | 编辑、改为就绪、停用、重新登录、立即刷新、删除 |
| `restricted` | 编辑、改为就绪、停用、立即刷新、删除 |

- 改为就绪会启用已停用的账户，并清除服务受限、账户整体的冷却与需要登录的标记，各模型的冷却保留到恢复时间；账户仍被 Google 拒绝时，下一次请求把它标回原状态并换用其他账户
- 刷新、停用、启用与保存在进行时，账户行显示当前步骤与已用时间（等待几个请求结束、读取权益与模型目录、核对验证状态），日志页有同样的步骤与结果

权益与模型目录的读取：

- “刷新全部”立即读取全部启用账户的权益与模型目录，在服务端运行，关闭或刷新管理页后继续，重新打开时显示进度与排队的账户
- 后台每 24 小时也会读取一次；请求的模型不在目录中时，服务先读取一个账户的目录再处理该请求
- 从未读取成功的账户权益显示为未知，并显示最近一次失败原因；已有目录的账户读取失败时照常使用，账户行显示“目录同步失败”与原因
- 读取报告 AI Studio 不支持当前出口地区时，已有目录的账户同样显示该原因
- 生成请求报告出口地区不受支持时，该账户进入“地区不支持”冷却，请求换到其他账户

服务受限（`restricted`）：

- Google 限制账户使用 AI Studio、账户未满足 AI Studio 的年龄要求或所属 Workspace 没有开放 AI Studio 时，账户进入该状态并显示原因与官网页面链接
- 启动、调度与后台读取都跳过该账户，不续签
- 在官网完成验证后，把账户状态改为“就绪”或点“立即刷新”都能恢复：立即刷新只载入一次页面，读取成功后恢复
- 从 Chrome、Cookie 与指纹浏览器导入时，服务受限的账户标出原因且不能导入

### 认证文件管理

认证文件默认存储在 `auth/` 目录：

| 路径 | 内容 |
| --- | --- |
| `auth/<Google 邮箱>/account.json` | 账户邮箱、代理、语言、时区和启用状态 |
| `auth/<Google 邮箱>/storage-state.json` | Google Cookie 与认证续签材料 |
| `auth/<Google 邮箱>/runtime-state.json` | 权益等级、模型资格、冷却状态与资源所属账户 |
| `auth/<Google 邮箱>/camoufox-cache/` | 该账户浏览器的网页缓存，服务停止时可删除 |
| `auth/.camoufox-startup-cache/` | 各账户按 Camoufox 版本与语言共用的浏览器启动缓存，服务停止时可删除 |
| `auth/.leases/<Google 邮箱>.lock` | 同一账户目录的跨进程占用锁 |
| `[用户缓存]/AIStudio2API/runtime-leases/<Google 邮箱>.lock` | 当前电脑上该邮箱的 WAA Worker 占用锁 |

账户邮箱同时作为目录名、管理页面标识和日志来源，统一使用小写形式。`.leases` 协调账户目录读写，用户缓存中的 runtime lease 保证同一邮箱在当前电脑上只有一个 WAA Worker。


## 详细文档

- [开发与贡献](docs/development.md)
- [Google AI Studio 协议规范](docs/protocol.md)
- [Build 通道](docs/build.md)
- [运行日志说明](docs/logging.md)
- [可复用逆向开发指南](docs/reverse-engineering.md)

## 重要提示

### 关于 Camoufox

本项目使用 [Camoufox](https://camoufox.com/) 浏览器来降低被检测为自动化脚本的风险。Camoufox 基于 Firefox，通过修改底层实现来保持真实的设备指纹。

Go 负责编码、调度、流式解码与公开协议；`WAA_BACKEND=camoufox` 时，受 WAA 保护的 `GenerateContent` 通过账户固定指纹 Camoufox 页面发送，保留原生 Firefox TLS/HTTP2、请求头、Cookie 与页面指纹。

`WAA_BACKEND=spidermonkey` 时，WAA 在服务进程内的 SpiderMonkey 中运行，按账户指纹模拟 Firefox 页面环境并以 Firefox 请求头直接发送，运行时不下载也不启动 Camoufox。账户页的浏览器登录仍使用 Camoufox，首次登录时按需准备。

### 使用限制

- **客户端管理历史**: Chat、Anthropic 和 Gemini 请求由客户端提交完整对话上下文
- **AI Studio 历史**: API 请求不保存到官网历史
- **Responses 会话**: `previous_response_id` 与 `previous_interaction_id` 共用最多 256 个响应节点，保存在 `runtime/states.db`，重启后仍可续接
- **认证有效期**: Chrome 导入账户保留 OAuth 续签材料，续签在 Windows 上执行，Linux、macOS、安卓与 Docker 中的 Chrome 导入账户失效后重新从 Windows 复制；带 `__Secure-1PSIDTS` 而不带设备绑定的 Cookie 导入账户在 SpiderMonkey 后端下由服务定时轮换会话，浏览器登录与非设备绑定的 Cookie 导入账户失效时服务自动尝试恢复；带设备绑定的 Cookie 副本约 2 小时内失效；无法恢复时在账户页重新登录

## 贡献

欢迎提交 Issue 和 Pull Request！

## 📈 Star History

<a href="https://star-history.com/#Mag1cFall/AIStudio2API&Date">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="https://api.star-history.com/svg?repos=Mag1cFall/AIStudio2API&type=Date&theme=dark" />
    <source media="(prefers-color-scheme: light)" srcset="https://api.star-history.com/svg?repos=Mag1cFall/AIStudio2API&type=Date" />
    <img alt="Star History Chart" src="https://api.star-history.com/svg?repos=Mag1cFall/AIStudio2API&type=Date" />
  </picture>
</a>
