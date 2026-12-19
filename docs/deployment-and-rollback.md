# 发布与回滚

**简体中文（默认）** | [English](deployment-and-rollback.en.md)

安装入口是[主 README](../README.md)。镜像和原生包都内置页面，可通过页面更新管理程序，也可替换完整安装包或镜像。配置、数据库、Agent 身份和游戏存档独立保留。

## 下载与版本

- [Package 工作流](https://github.com/lcy0828/dst-admin-go/actions/workflows/package.yml) 构建 Linux amd64 和 macOS arm64 原生包；版本标签或明确启用的手动发布会将测试通过的镜像推送到 GHCR，配置镜像仓库凭据后同步发布到 Docker Hub 和阿里云，不重复构建。
- 国内正式部署使用 `registry.cn-hangzhou.aliyuncs.com/dstadmin/dst-admin-go:latest`，其他地区使用 Docker Hub 的 `lcy0828/dst-admin-go:latest`，需要固定版本时将 `latest` 替换为 `vX.Y.Z`。Docker Hub 的控制端、Agent、Runtime 标签分别加 `controller-`、`agent-`、`runtime-` 前缀，例如 `agent-latest`、`agent-v1.0.0`。
- 手动明确启用镜像发布时使用 `ghcr.io/lcy0828/dst-admin-go/all-in-one:preview`、`control-plane:preview`、`agent:preview` 和 `dst-runtime:preview`；同次构建另有 `sha-后端完整提交号` 标签。前端或手动重建仍可能改变同一后端提交的产物，精确复现请固定镜像 digest 与前端提交。
- `vX.Y.Z` 标签触发正式发布：生成版本镜像，所有原生包与镜像检查通过后更新四类镜像的 `latest` 标签，并创建包含完整原生包、独立 Agent 包与 SHA-256 的 GitHub Release。独立 Agent 包使用固定文件名，可通过 `releases/latest/download/dst-admin-agent-linux-amd64.tar.gz` 下载最新正式版。`vX.Y.Z-rc.N` 等候选版只发布对应版本和预发布 Release，不覆盖 `latest`。
- `dst-admin -version` 输出后端版本、提交、前端提交和 `embeddedWebUI`；原生 `manifest.json` 另记录工具链、锁文件哈希。镜像可通过 `docker image inspect` 查看 `io.dst-admin.frontend.commit`。

## 从一个仓库打包

构建机需要 Git、Node.js 22+。原生构建另外需要 Go 工具链（见 `go.mod`）和 C 编译器；镜像构建需要 Docker Buildx，Go/Node 编译在镜像构建阶段进行。

```bash
# 包含最新正式前端的原生包，自动使用当前系统/架构
node deploy/scripts/build-native-release.mjs --version preview-local --output ./dist

# 包含页面的镜像
node deploy/scripts/build-image.mjs --kind all-in-one --tag dst-admin/all-in-one:preview
node deploy/scripts/build-image.mjs --kind control-plane --tag dst-admin/control-plane:preview

# 远程执行端与独立世界运行镜像
node deploy/scripts/build-image.mjs --kind agent --tag dst-admin/agent:preview
node deploy/scripts/build-image.mjs --kind dst-runtime --tag dst-admin/dst-runtime:preview
```

默认从 [GitHub 前端仓库](https://github.com/lcy0828/dst-admin-vue)的 `master` 获取最新已提交源码，并在本次构建中固定 SHA。前端下载、`npm ci` 或构建失败会让打包失败，不使用工作区旧 `dist/` 顶替。原生管理二进制使用 `webui` 构建标签内嵌页面，生成文件不会提交到 Git。

可选参数：

| 参数 | 用途 |
| --- | --- |
| `--frontend-ref SHA` | 固定已知兼容的前端版本 |
| `--frontend PATH` | 使用指定前端检出的已提交 HEAD，忽略未提交修改 |
| `--frontend-repository URL` | 指定可认证的源码地址，例如 GitHub SSH URL |
| `--version VERSION` | 写入发布版本 |
| `--platform linux/amd64` | 镜像目标平台；All-in-One 和游戏 Runtime 使用 amd64 |
| `--push` | 将镜像推送到 `--tag` 指定仓库；默认只加载到本机 Docker |

私有前端需要 Git 读取权限。HTTPS 可使用已配置的 Git credential helper；SSH 示例：

```bash
node deploy/scripts/build-native-release.mjs --version preview-local \
  --frontend-repository git@github.com:lcy0828/dst-admin-vue.git
```

原生管理服务依赖 CGO/SQLite，应在目标系统和架构构建；不要直接把 macOS 产物复制到 Linux。发布包包含 `dst-admin`、`dst-admin-agent`、`dst-map-renderer`、`mod-local-setup` 和 `deploy/`。

`DST_ADMIN_WEB_ROOT` 仅作为显式外部页面覆盖入口保留。使用内嵌发布包时清除旧覆盖变量，以免继续加载旧页面。裸 `go build ./cmd/admin-api` 供开发使用，不会自动下载或嵌入前端。

## GitHub Actions

本地 `git commit` 不触发 GitHub Actions；推送代码后才触发。后端 CI 运行 Go 测试、race、vet、漏洞扫描及编译，前端 CI 运行检查、测试及构建。Package 复用 Backend CI 作为前置检查，并固定同一次构建使用的前端 SHA。

| 操作 | 自动执行 | 发布行为 |
| --- | --- | --- |
| 推送普通分支或提交 PR | 对应仓库的 CI | 不发布 |
| 推送后端 `master` | CI、完整打包及启动检查；原生包保存在 Actions artifacts | 不推送镜像，不创建 Release，不更新 `latest` 或 `preview` |
| 推送 `vX.Y.Z` 标签 | 检查、打包、发布 | 正式 Release、版本镜像，全部检查通过后更新 `latest` |
| 推送 `vX.Y.Z-rc.N` 标签 | 检查、打包、发布 | 预发布 Release 和版本镜像，不更新 `latest` |
| 手动运行 Package | 默认仅检查和打包 | 仅明确勾选 `publish_images` 才发布 `preview` 镜像；不创建 Release |

前端私有仓库通过后端 Actions secret `FRONTEND_READ_KEY` 中的只读 deploy key 检出；公有仓库不需要该密钥。密钥只用于获取源码，不进入构建上下文。GHCR 推送使用当前仓库 `GITHUB_TOKEN` 的 `packages:write` 权限。更换前端仓库时同时调整工作流地址和授权。

启用 Docker Hub 同步：

1. 在 Docker Hub 创建 `lcy0828/dst-admin-go` 仓库，并创建具有 Read & Write 权限的 Access Token。
2. 在 GitHub 仓库 **Settings → Secrets and variables → Actions** 添加 `DOCKERHUB_TOKEN`。登录用户名默认 `lcy0828`；使用其他登录账号时添加 `DOCKERHUB_USERNAME` secret。目标命名空间由工作流中的 `DOCKERHUB_NAMESPACE` 指定。
3. 推送正式版本标签，例如 `git tag v1.0.0 && git push origin v1.0.0`（`origin` 指向 GitHub 仓库）。

启用阿里云 ACR 同步：

1. 在杭州地域创建命名空间 `dstadmin` 和仓库 `dst-admin-go`。在 ACR **访问凭证** 中设置固定登录密码；这里使用的是镜像仓库登录密码。
2. 在 GitHub Actions **Secrets** 添加 `ALIYUN_USERNAME`（ACR 登录用户名）和 `ALIYUN_PASSWORD`（固定登录密码）；在 **Variables** 添加 `ALIYUN_NAMESPACE=dstadmin`。
3. 后续 Package 发布会同步到 `registry.cn-hangzhou.aliyuncs.com/dstadmin/dst-admin-go`，服务标签与 Docker Hub 一致，如 `latest`、`agent-latest`、`agent-v1.0.0`。

补传已有正式版时，在 Actions 运行 **Sync Alibaba Cloud images**，填写 `version=v1.0.0`。它直接复制 GHCR 中已发布的四种镜像，保留构建内容；正式版本号同时同步 GHCR 当前的 `latest`，候选版只同步对应版本。只填写 `latest` 时仅同步最新正式标签。拉取私有 ACR 仓库前，在部署机器运行 `docker login registry.cn-hangzhou.aliyuncs.com`。

未配置某个镜像站的凭据时会跳过该镜像站，并在 Actions 摘要中注明；凭据失效或推送失败会使任务失败。手动运行默认关闭 `publish_images`，所有镜像仓库均不发布；手动运行始终不创建 GitHub Release。All-in-One、控制端和 Agent 的启动检查保持 180 秒，Runtime 检查启动包装器。

前端提交不会直接修改已安装服务，也不会自动发布后端。主分支构建不发布镜像；要让正式用户通过 `latest` 获得修复，需要发布新的 `vX.Y.Z` 标签，不覆盖已发布标签。需要新页面时运行主仓库 Package 工作流；也可用 `frontend_ref` 输入指定回滚版本。手动构建默认不发布镜像，明确勾选后只发布预览镜像；标签发布附件只有对应标签流水线成功后可下载。

发布前可手动运行 Package，填写 `verification_version`（例如 `v1.2.6`），并保持 `publish_images` 关闭。此模式验证完整包、在线更新和镜像，但不创建 Release、不上传镜像，也不更新 `latest`；全部通过后再推送正式版标签。

## 页面在线更新

支持在线更新的 Linux amd64、macOS arm64 正式版在顶部显示管理服务版本；发现新版时显示提示。在 **系统设置 → 软件更新** 检查 GitHub 最新正式版，确认后下载更新包、校验 SHA-256 和平台、切换程序并重启管理页面。页面显示下载进度和速度，连接恢复后自动刷新。自动下载来源优先 GitHub，连接失败时使用 GHFast，也可手动选择来源。开发构建和未提供更新包的版本仅显示版本与发布链接。

更新只替换管理程序、内嵌前端及随包工具。正在运行的游戏房间继续运行；更新前需等待备份、游戏下载等后台任务完成。页面提供检查新版、更新和失败重试，只允许向前升级。新版在 60 秒内完成启动且连续健康 10 秒后才正式启用；失败时自动恢复原程序，恢复结果在重启后保留。此过程不恢复、删除或覆盖配置、数据库和存档；含不兼容数据库或基础依赖变化的发行版必须采用完整升级流程。

更新内容持久保存在配置文件旁的 `software-updates/`：All-in-One 默认是 `/opt/dst/control/software-updates`，控制端默认是 `/var/lib/dst-admin/software-updates`。保留原有数据挂载后，容器重启或重建继续使用已启用的程序；首次换用更高版本的基础镜像时会验证新程序，失败则恢复已验证的旧程序，重启同一镜像不会反复启用失败版本。可用 `DST_ADMIN_UPDATE_DIR` 指定独立可写目录，运行用户需要写入权限和执行权限；不要把更新目录放进 `noexec` 挂载。

Compose 默认允许写入容器根文件系统。需要只读部署时可设置 `DST_ADMIN_READ_ONLY=true`，或直接修改 `read_only` 为 `true`；只要数据挂载和临时目录可写，在线更新仍可使用。无需 `.env`。在线更新不修改原镜像，镜像标签仍表示基础版本，以页面显示的程序版本为准。

首次使用此功能需安装包含更新启动器的版本；旧版不能仅通过页面添加启动器。普通更新不需要重新拉取镜像；系统库、SteamCMD、部署脚本等基础环境变更仍需更新镜像。独立 Agent 不随当前管理服务更新，在机器管理中单独升级。使用内嵌页面时请清除 `DST_ADMIN_WEB_ROOT`，避免外部旧页面覆盖新界面。

正式 Release 包含 `dst-admin-update-linux-amd64.tar.gz` 或 `dst-admin-update-darwin-arm64.tar.gz` 及对应 `.sha256`，并附带供国内代理检查版本的 `dst-admin-release.json`。更新包只含 `dst-admin`、`dst-map-renderer`、`mod-local-setup` 和校验清单；CI 验证文件、内嵌前端及更新/自动恢复流程。兼容协议变更需发布新的完整基础版本，不得将不兼容的数据迁移当成可自动恢复的普通更新。

### 独立 Agent 在线更新

在 **机器与连接 → 选择机器 → 诊断 → Agent 软件更新** 查看该节点的当前发行版、检查新版、更新或重试。新版 Agent 的 Linux amd64/arm64、macOS amd64/arm64、Windows amd64 二进制，以及 Docker Agent 均使用持久化版本目录和稳定启动器，页面更新无需更换镜像或手动重启系统服务。Windows 此处指 Agent 程序更新，不扩大其游戏运行能力。

默认由 Agent 自行检查并下载官方包；可选择 GitHub 或国内代理。节点无法访问下载源时，选择 **控制端传包**，控制端仅转发一次受信官方包，Agent 仍负责校验和安装。控制端更新不会自动更新所有 Agent，请分别确认目标节点。后台不定时下载新版；只在打开更新面板、主动检查或执行更新时工作。

更新包包含 Agent 和随包工具，文件名为 `dst-admin-agent-update-<平台>.tar.gz`，并提供对应 `.sha256`。新版在 60 秒内启动并重新建立经过验证的控制连接，连续健康 10 秒后正式启用；启动或重连失败会自动恢复旧程序。更新前需等待该 Agent 的其他命令完成；运行中的游戏进程继续运行，Agent 身份、配置、运行状态和存档保留。短暂断网会继续跟踪更新；等待超时后可点击重新连接查看原任务，不重复安装。下载更新包期间不能热应用管理角色或目录变更，请等待下载完成。

更新目录默认位于 Agent 配置旁的 `software-updates/`，Docker 默认 `/var/lib/dst-admin-agent/software-updates`；可用 `DST_ADMIN_AGENT_UPDATE_DIR` 指定。该目录必须可写、可执行，并保留原有数据挂载。旧 Agent 首次接入需要升级一次安装包或镜像，获得启动器；之后通过页面更新。`-version` 显示兼容性使用的 Agent 协议版本，`-build-info` 显示发行版构建信息，页面以发行版为准。

## 换机与系统重装

请参阅[异地备份与房间副本](automation.md#异地备份与房间副本)和[整机恢复步骤](machine-recovery.md)。

## 完整升级与回滚

1. 在页面正常保存并停止受影响房间，确认进程退出。停止 native 管理服务或 Agent 本身不等于停止游戏。
2. 备份当前生效配置、数据库、Agent 身份/操作状态和所有目标节点的存档。SQLite 停写后复制完整状态，或使用一致性 `.backup`；不要仅复制正在写入的主数据库文件。
3. 保留旧镜像 digest 或原生包，验证新包 SHA-256。预览版本升级先在独立目录检查启动和页面。
4. Docker 保留 Compose 中的原端口和数据挂载，替换镜像后 `up -d`。原生安装脚本使用当前生效配置的独立副本，不能重新套初始模板；Linux 安装后显式重启，macOS 安装脚本会重启 LaunchAgent。
5. 检查页面、登录、房间列表、Agent 在线状态，再按需启动原房间并检查真实游戏日志。

若使用自定义服务托管，也可将原生包放在 `ROOT/releases/版本目录`，用 `deploy/scripts/activate-native-release.sh --root ROOT --release 版本目录` 原子切换 `current`，用 `--rollback` 切回 `previous`。服务应事先配置为运行 `ROOT/current/dst-admin`；该工具只切换链接，不改配置、存档或重启进程。普通安装脚本复制到固定路径，不会自动使用此链接。

回滚二进制前检查数据库兼容性。需要恢复旧数据库时使用匹配的备份，并单独核对游戏存档的恢复时间点；只切换程序不会恢复数据。不要删除存档、Agent 状态或锁文件来解决版本冲突。

## Nginx 同源反向代理

Web、`/api` 与 `/agent` 必须路由到同一个管理服务。配置有效 TLS 证书，并在 Nginx `http` 块定义：

```nginx
map $http_upgrade $dst_connection_upgrade {
    default upgrade;
    '' close;
}
```

在对应 HTTPS `server` 中：

```nginx
location / {
    proxy_pass http://127.0.0.1:8000;
    proxy_http_version 1.1;
    proxy_set_header Host $host;
    proxy_set_header X-Real-IP $remote_addr;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection $dst_connection_upgrade;
    proxy_read_timeout 7200s;
    proxy_send_timeout 7200s;
    proxy_request_buffering off;
    proxy_buffering off;
}
```

管理服务需设置 `DST_ADMIN_TRUSTED_PROXIES` 为实际反向代理的 IP 或 CIDR，例如原生部署的 `127.0.0.1,::1`，然后重启管理服务。Docker 中请填写容器实际看到的代理地址；不要直接照抄回环地址或信任所有来源。未设置时会忽略转发 IP 头，IP 白名单和登录限流按直接连接的地址判断。

All-in-One 默认上游端口为 `8080`。按实际存档上传限制设置 `client_max_body_size`，不要向公网同时暴露未加密的管理入口。

## 密钥轮换

在 Agent 安全设置生成新密钥前，准备所有连接节点的更新计划。保存新密钥到各节点受保护配置，重启对应连接并确认恢复在线。丢失旧密钥或轮换后未更新节点会导致 Agent 离线；密钥不能写进 URL、普通日志或公开 issue。
