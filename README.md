# Build Your Own Docker with Go

这个仓库保留了用 Go 与 Shell 学习 Linux 容器原语的 Runtime Lab，并提供单人自托管的 Agent 执行原型。浏览器可以提交任务、查看执行进度、刷新恢复和取消。Control Plane 持久化会话和模型决策，非特权 Worker 通过 HTTPS 领取任务，在同一 Run 的 Sandbox 中顺序执行多段 Python。

> **安全边界：** Runtime Lab 会以 root 权限操作 namespace、OverlayFS、cgroup 和宿主机网络。只应在专用 Linux 虚拟机或其他可丢弃环境中运行；不要用它执行不受信任的代码。

## 从浏览器运行多轮 Agent

在专用 Linux 虚拟机中准备 PostgreSQL 17 测试实例并设置 `AGENT_TEST_DATABASE_URL`，然后运行以下命令。首次准备需要网络，演示使用本地模型模拟器，无需模型 API Key。

```bash
python3 tests/prepare-profile-sources.py
sudo -v && make agent-demo
```

打开 `AGENT_CONSOLE_URL`，提交 JSON 整数数组。第一段 Python 从 stdin 写入文件，第二段重新打开文件求和。可以在两段之间刷新浏览器，完成后展开记录查看工具源码和执行结果。完整环境、常驻服务和验收步骤见[多轮演示手册](docs/agent-demo.md)。

刷新时，控制台会核对用户消息和对应的 Run，防止漏掉另一标签页刚提交的任务。中断的模型预览不会写入历史。可在同一台 Linux 验收机运行 `make test-agent-browser` 检查双标签页恢复、断线续传和取消。

每个会话同时只允许一个未结束的 Run，不同会话可并发。默认两个 Sandbox 槽位，满载时保留已生成的调用。每个 Run 最多 8 次工具调用和 12 次模型请求，默认累计执行预算 10 分钟。Python 错误可返回模型修正。当前未接入附件授权、制品下载与滚动历史摘要，部署和隔离边界见手册。

## 面试演示

针对 VMware Ubuntu 的 [演示手册](docs/interview-demo.md) 将简历主张对应到真实 Linux / PostgreSQL 场景，包含前置检查、离线准备、讲解顺序、成功判据和故障定位。先以普通用户运行 `make demo-prepare`；刷新 `sudo -v` 后运行 `make demo-doctor`。配置专用测试数据库并通过 `make demo-verify` 后，现场用 `make demo SCENARIO=files` 开始，也可选择 `runtime`、`lifecycle`、`security`、`resources`、`worker`、`capacity`、`recovery`、`expiry`。

准备好的源码和产物摘要必须匹配；所有演示拒绝零测试、跳过和缺少必需用例，每次运行保留新日志。`make demo` 运行全部演示，不能代替整体验收。当前能力和原型边界以演示手册及下文为准。

## 仓库结构

- `cmd/runtime-lab`：Go Runtime Lab 的标准命令入口。
- `internal/runtimelab`：标准入口与兼容入口共享的实验实现。
- `with_Go`：保留原有调用方式的兼容入口。
- `with_shell`：Shell 版对照实验；仅用于教学和行为比较。
- `tests`：面向公开命令入口的 Linux 验收测试。
- `cmd/profile-bundle`：构建和 root-owned 安装 `python-data-v1` Profile Bundle 的公开工具。
- `cmd/sandboxd`：Linux 上的特权 Sandbox Supervisor 入口；仅开放受限本地协议，不接受通用宿主机命令或路径。
- `cmd/agentctl`：Control Plane 运维入口，提供 PostgreSQL 迁移、只读版本检查和 Worker 凭据管理。
- `cmd/control-plane`：独立提供 Worker HTTPS API 和可选的本地 Operator Console，启动前检查数据库和迁移就绪。
- `cmd/worker`：非特权 Linux Worker，领取 Execution、调用本地 Supervisor 并幂等上报结果。
- `profiles/python-data-v1`：锁定的 Runtime Profile 输入与候选 System Call Policy。
- `docs/adr` 与 `CONTEXT.md`：目标系统的架构决策和上下文文档。
- [`CONTRIBUTORS.md`](CONTRIBUTORS.md)：项目贡献者与协作者署名。

## 贡献者与协作者

感谢所有帮助这个项目成长的人与协作工具；完整署名见 [`CONTRIBUTORS.md`](CONTRIBUTORS.md)。

## Linux 前置条件

- 构建与测试支持基线是 GitHub-hosted `ubuntu-latest`；其他 Linux 发行版需要提供等价工具。
- Go 版本以 [`go.mod`](go.mod) 为准。
- Linux 内核支持 user/mount/PID/network namespace、OverlayFS 和 cgroup v2。
- 命令行提供 `bash`、`make`、`python3`、iproute2 的 `ip`、`iptables`、`mountpoint` 和 `unshare`。
- 实际启动 Runtime Lab 时需要 root 权限，并在当前工作目录准备 `rootfs/`。

## 构建与验证

在干净的 Linux checkout 根目录运行：

```sh
make check
```

该命令依次检查 Go 格式、静态分析、测试、构建和 Shell 语法。也可以分别运行：

```sh
go vet ./...
go test ./...
go build ./...
bash -n with_shell/*.sh
```

GitHub Actions 会在 Ubuntu 上对 push 和 pull request 执行同一个 `make check`，因此本地与 CI 使用相同的验收入口。

T17 增加 `agentctl migrate`：在 PostgreSQL 17 上逐文件事务化应用迁移，将 SQL 变更与版本记录一起提交；重复执行报告当前版本，并校验已应用文件的名称与 SHA-256。并发命令通过数据库 advisory lock 串行执行，超时主动取消 SQL，失败后保留已提交版本。第一份迁移只建立 `control_plane` schema，业务表由后续 ticket 引入。命令、环境配置和新增迁移流程见 [`迁移合同`](docs/agentctl-migrations.md)，原理与实验见 [`T17 学习笔记`](docs/learning/t17-postgresql-migrations.md)。

设置指向专用测试 PostgreSQL 的 `AGENT_TEST_DATABASE_URL` 后，运行 `make test-migrations` 执行真实 CLI 验收；该入口缺少配置时会失败。普通 `go test ./...` 未配置数据库时会明确跳过数据库用例。CI 有独立 PostgreSQL 17 service job，覆盖初始化、重复运行、只读状态、中途回滚、历史校验、并发和超时恢复。

Profile Bundle 另有一个 Linux root 验收 job：它校验锁定下载、两次可复现构建、root-owned 原子安装、恶意 Bundle 拒绝以及真实 CPython 内容 smoke。格式和命令合同见 [`docs/profile-bundle-v1.md`](docs/profile-bundle-v1.md)。

Sandbox Supervisor 协议测试必须以普通 Linux 用户运行，通过真实 Unix socket 验证版本、封闭 operation 集合、严格消息解析、受信路径和权限边界。T04 已实现创建真实 Sandbox：配置预留的 subordinate UID/GID 后，`sandboxd` 建立独立 user/mount/PID/network namespace，将 Runtime Profile 作为只读私有根挂载，通过 `pivot_root` 脱离旧根，再返回 `sandbox_id`。三个 subordinate-ID 参数全部为零时保留仅验证协议的模式，创建仍返回 `operation_unavailable`。配置与协议合同见 [`docs/sandbox-supervisor-protocol-v1.md`](docs/sandbox-supervisor-protocol-v1.md)。

在已安装 Go、`sudo` 和 util-linux 的专用、可丢弃 Linux 环境中，以普通用户运行真实创建验收：

```sh
bash tests/run-sandbox-creation-linux.sh
```

这个创建验收入口构建工具和可信测试探针，再在隔离的 Linux 测试环境中验证身份映射、只读根、旧宿主根不可达和描述符边界。T04 探针通过 `nsenter` 启动；该阶段的原理与实验记录保留在 [`T04 学习笔记`](docs/learning/t04-sandbox-creation.md)。

T05 已接入 Profile Bundle 中的真实 Sandbox Init：可信 PID 1 通过私有继承管道处理顺序 Python Execution，Workload 使用内部 UID/GID 1000，共享同一 Workspace；每次执行结束后先终止并回收后代，再允许复用。准备经过摘要校验的源码缓存后，可运行 `PROFILE_BUNDLE_SOURCE_CACHE=/absolute/path/to/cache bash tests/run-sandbox-init-linux.sh` 验证真实 CPython 连续执行及 T06 生命周期。T05 的设计与测试记录见 [`T05 学习笔记`](docs/learning/t05-sandbox-init.md)。

T06 增加公开 `DestroySandbox` 调用，并处理执行中断连、Init 丢失、创建阶段失败及服务正常关闭时的清理。销毁完成后才能释放身份范围；已结束的 Sandbox ID 在本次 Supervisor 运行期间不可复用。清理遇到陌生文件或被替换的目录会返回 `cleanup_failed`，保留现场供修复后重试。完整客户端示例、设计取舍和测试证据见 [`T06 学习笔记`](docs/learning/t06-sandbox-lifecycle.md)。Supervisor 崩溃后的持久恢复不在 T06 范围内。

T08 在 Python 启动前清空 Workload 的 capability 集合、设置不可撤销的 `no_new_privs`，并安装与 Profile Bundle 摘要绑定的 seccomp 白名单。策略仅支持 Linux amd64，检查完整 64 位参数，拒绝 namespace 创建、未审阅的 `clone` 标志和其他 syscall ABI；禁止调用返回 `EPERM`。真实 Linux 验收覆盖 Python 数据处理、线程与子进程继承、参数边界、策略篡改和拒绝后的复用。权限设置时机、白名单兼容问题和方案取舍见 [`T08 学习笔记`](docs/learning/t08-system-call-policy.md)。

T09 使用持续存在的 Sandbox cgroup v2 父组执行 CPU、内存、swap 和 PID 资源预算，Init 与每次 Execution 使用独立子组。默认预算为 2 CPU、1 GiB 内存、禁用 swap、64 个内核任务，均由可信启动配置决定。内核 CPU 节流与内存/PID 超限分别报告；跨 Execution 留存的 Workspace 内存继续计入父预算。运行验收需要已委派 `cpu memory pids` 控制器的 cgroup v2 父目录，可通过 `SANDBOX_TEST_CGROUP_PARENT` 指定。原理、方案比较与代码阅读路线见 [`T09 学习笔记`](docs/learning/t09-resource-budgets.md)。

T12 增加每次 Execution 的可信执行期限，默认 60 秒，可通过 `sandboxd --execution-timeout` 配置。超时后终止该次执行的全部后代，等待 Init 回收并移除 Execution cgroup，再返回 `timed_out`；清理成功时同一 Init 和 Workspace 可供后续执行复用。客户端取消和显式销毁仍终止整个 Sandbox。实现原理、替代方案、竞态与验证方法见 [`T12 学习笔记`](docs/learning/t12-execution-deadlines.md)。

T11 将 stdout、stderr 的默认捕获额度分别设为 1 MiB，支持可信启动配置、独立截断标记与有界结果快照。超出额度的输出继续被读取并丢弃；`GetExecutionResult` 重复读取已经完成的结果，不重新执行代码。结果暂存有条目数和总预留字节上限，显式销毁 Sandbox 时释放，Supervisor 重启后不保留。协议传输、并发管道、生命周期和替代方案见 [`T11 学习笔记`](docs/learning/t11-bounded-execution-results.md)。

T10 将 Workspace 与 `/tmp` 的存储预算纳入可信启动配置：默认分别为 512 MiB / 5,000 个文件名额和 16 MiB / 1,023 个文件名额。独立 tmpfs 在执行中拒绝超额分配，目录、链接和仍打开的已删除文件继续占用相应额度；状态和占用跨 Execution 保留，释放后可复用。字节预算计算实际分配的数据页，T14 另行限制输出提取的逻辑长度。配置、内核计费、与 cgroup OOM 的区别、方案取舍及实验见 [`T10 学习笔记`](docs/learning/t10-storage-budgets.md)。

T14 为 `execute_python` 增加 `output_paths`：只提取显式声明、位于 `/workspace/output` 内的稳定普通文件。提取在后代终止并回收后进行，通过目录描述符逐段解析，拒绝路径穿越、符号链接、硬链接、特殊文件、跨文件系统访问和已观察到的替换或内容变化；任一文件不合格时整批不返回。默认限制单文件 20 MiB、每次 Execution 32 MiB、每个 Sandbox 累计 100 MiB，以及每次 16 个声明文件。结果包含字节快照、大小与 SHA-256，未声明文件继续留在 Workspace；重复读取已完成结果不重新执行或读文件。接口、预算与暂存生命周期见 [`Supervisor 协议`](docs/sandbox-supervisor-protocol-v1.md)，实现取舍和验证记录见 [`T14 学习笔记`](docs/learning/t14-declared-output-extraction.md)。

T13 增加创建时固定的只读附件输入：可信启动参数 `--attachment-root` 指定暂存区，请求只传 `staging_id` 和沙箱内文件名。Supervisor 拒绝路径穿越、链接、特殊文件、可写或错误所有者的来源，并限制最多 16 份、单份 20 MiB、合计 100 MiB。每个输入和整个 input 目录都挂载为只读，附件 FD 在进入 Init 前关闭；坏输入在创建前拒绝，创建中失败沿用完整清理和可重试合同。当前暂存文件需由可信组件准备，Conversation 授权与文件上传仍由后续 ticket 实现。

T07 增加只含 `/dev/null`、`/dev/zero` 的定额只读设备视图，并将独立 `/proc` 设为只读、遮蔽固定敏感条目。真实 Linux 验收检查宿主文件和 socket 不会被继承，以及独立于 seccomp 的入站、出站网络隔离。设计、替代方案、暂存区权限和旧 Profile 升级要求见 [`T13/T07 学习笔记`](docs/learning/t13-t07-sandbox-boundary.md)。这仍是共享 Linux 内核的受约束沙箱，不代表完整 Agent 平台或任意攻击条件下的安全保证。

T15 的 `make test-sandbox-acceptance` 将完整 Execution/Lifecycle 与创建验收组合执行，保留独立日志，任一失败、跳过或零测试都拒绝通过。设置 `PROFILE_BUNDLE_SOURCE_CACHE` 后也可直接运行 `bash tests/run-sandbox-acceptance-linux.sh`。覆盖矩阵与内核实测记录见 [`T15 联合验收`](docs/learning/t15-kernel-acceptance.md)。另有 [`三组文件演示`](docs/learning/sandbox-file-demo.md)：正常 CSV 处理、六种输入修改拒绝、恶意来源拒绝，均可通过脚本重复执行。

T22–T24 已接通 Worker 身份、PostgreSQL Execution 队列和单次沙箱执行：`agentctl worker` 管理独立凭据，数据库只存摘要；Worker 通过 HTTPS 长轮询领取带代际和期限的 Lease。领取与结果提交使用事务和行锁，拒绝错误 Worker、代际与过期结果；结果确认丢失时只重报同一快照，不重新执行 Python。Worker 以非 root 账户运行，确认或失败退出后独立清理 Sandbox。

T27 增加默认 2 个 Sandbox 的 Worker 容量：领取与预留在同一事务中完成，结果提交后仍占名额，直到 Supervisor 确认清理成功才释放。T31 增加创建前的 Sandbox 绑定、心跳续期和同 Worker 的有界恢复；HTTPS 暂时断连时保留原 Sandbox 和本地执行连接，恢复前检查 Init 与 Sandbox 存活。窗口到期后以 `worker_lost` 结束，不自动重派或重跑不确定的 Workload。实现、取舍、故障演示与代码阅读顺序见 [T27/T31 学习笔记](docs/learning/t27-t31-worker-capacity-recovery.md)。

`make test-worker-api` 验证真实 PostgreSQL 上的凭据、容量竞争、不可变结果和恢复状态；`make test-worker-execution` 验证真实 Linux、TLS、Supervisor 和 Python，包括两并发一等待、清理失败保留占用、原 Sandbox 断连恢复、恢复超时、私有 CA、非 root Worker 与二进制输出。两者均要求专用 `AGENT_TEST_DATABASE_URL`，Linux 入口拒绝跳过或缺少必需用例。联合验收还覆盖多轮文件复用、报错修正、预算耗尽、跨会话并发、取消和重启恢复。`make test-agent-browser` 使用真实 Chrome。Control Plane 的两个入口均限 loopback。[Worker API 合同](docs/worker-api-v1.md)说明配置和失败语义，[T22–T24 学习笔记](docs/learning/t22-t24-worker-execution.md)保留前一阶段的事务、租约和幂等设计。

## 使用 Go Runtime Lab

查看标准入口和兼容入口的参数：

```sh
go run ./cmd/runtime-lab --help
go run ./with_Go --help
```

在已经准备好 `rootfs/` 的专用 Linux 环境中先构建命令：

```sh
mkdir -p .cache/runtime-lab
go build -o .cache/runtime-lab/runtime-lab ./cmd/runtime-lab
```

再启动实验容器：

```sh
sudo .cache/runtime-lab/runtime-lab -m 100M -c 20 10.200.1.2 /bin/sh
```

构建以普通用户执行，避免 sudo 的 PATH 找不到 Go 或现场重新下载工具链。IP 使用固定 bridge 子网 `10.200.1.2`–`10.200.1.254`；`-id` 只接受已存在的 8 位小写十六进制容器目录，且只应在前一次执行退出后串行恢复。无效参数在分配资源前拒绝，容器退出码会传给调用者。需要自动准备 rootfs 并隔离宿主网络的面试演示时，使用 `make demo SCENARIO=runtime`。

运行产生的 `containers/` 和 `rootfs/` 是本地可变状态，不纳入版本控制。

## Shell 对照实验

Shell 版本保留用于观察相同 Linux 原语的组合方式：

```sh
sudo bash with_shell/net-setup.sh
sudo bash with_shell/run-mini-container.sh 10.200.1.2 /bin/sh
```

它没有生产级输入验证、隔离强化或故障恢复保证，不能作为安全边界。
