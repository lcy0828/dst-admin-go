本目录为本机 Runtime 和 Agent 内置同一份 Linux x64 兼容包，默认优先选择兼容构建。
LuaJIT2 来自 [fesily/DontStarveLuaJIT2](https://github.com/fesily/DontStarveLuaJIT2)，
原作者为 [fesily](https://github.com/fesily)。

默认稳定兼容包 **3.4.3 / `4aed5dc-debian12`** 基于上游正式稳定版
[v3.4.3](https://github.com/fesily/DontStarveLuaJIT2/releases/tag/v3.4.3)（提交
[`4aed5dc`](https://github.com/fesily/DontStarveLuaJIT2/commit/4aed5dcc854a71af7f8e5fda778bbc09db410459)），
在 Debian 12 上重新构建。上游稳定版目录同为 **v3.4.3**；上游原包需要更新的系统运行库。
可选的 **3.7.0 / `1593577-debian12`** 基于上游[预览版](https://github.com/fesily/DontStarveLuaJIT2/releases/tag/preview-50249281685-1593577)
（提交 [`1593577`](https://github.com/fesily/DontStarveLuaJIT2/commit/159357787f13fdb033e9b26ebfb48ed28b60fd35)）。
它使用分开的插件清单，安装时检查 VM 核心与 Lua 插件入口。只有手动选择才安装此版本。
“检查上游更新”只读取正式稳定版。

兼容构建保留上游 VM 参数，补充 GCC 12 构建兼容、确定的构建时间、虚拟 CPU 的通用
Tracy 计时器，并排除仅实现 Windows API 的原生插件。
显式 `-lua_vm_type` 选择同时应用到原生和 Lua 配置，避免 Mod 默认值在启动时切回 `jit`。
包内 `dst_admin_build.json` 记录上游及子模块提交、补丁摘要；`licenses/` 包含原项目、
LuaJIT、Frida、Lua 5.1 和依赖许可。

构建配方和可复现打包工具见 [`deploy/luajit`](../../../deploy/luajit)。生成 ZIP 后，
将同名 `.manifest.json` 的条目合入本目录 `manifest.json`。CI 会检查内置库不超过
Debian 12 的 GLIBC / GLIBCXX / CXXABI 基线，并拒绝要求可执行栈的内置库。

读取版本目录只读元数据，不展开、下载或安装。安装时由所选节点校验 SHA-256、包结构
和动态依赖，然后事务性替换运行文件；不执行上游安装脚本，不修改用户存档。
控制端传包是独立的可选入口。

The local Runtime and Agent embed the same Debian 12 builds of upstream stable
v3.4.3 at `4aed5dc` and opt-in preview v3.7.0 at `1593577`. Upstream discovery
tracks stable releases only. See the [English installation guide](../../../docs/luajit-installation.en.md)
for supported platforms, installation and save protection.
