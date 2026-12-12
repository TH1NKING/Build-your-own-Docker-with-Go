# 在浏览器验证多轮 Python 执行

## 先运行一次

在可丢弃的 x86_64 Linux 虚拟机中，用普通账户打开仓库根目录。需要 Go 1.26.1、Bash、GNU Make、Python 3、util-linux、sudo，以及已启用 user namespace 和 cgroup v2 的内核。父 cgroup 需要委派 `cpu memory pids` 并支持 `cgroup.kill`。如果根目录没有委派，设置 `SANDBOX_TEST_CGROUP_PARENT` 指向已经配置好的父目录。请为测试保留 UID 200000–331071 和 GID 400000–531071，避免和虚拟机里既有账户或容器映射重叠。

使用独立 PostgreSQL 17 测试实例。测试需要创建、删除临时数据库和角色的权限。已有专用实例时直接配置 `AGENT_TEST_DATABASE_URL`。下面的命令只用 Docker 承载测试数据库，Python 由本仓库的 Sandbox Supervisor 和 Init 执行。

```bash
set -e
python3 tests/prepare-profile-sources.py
go mod download
docker run --rm -d --name agent-lab-pg \
  -p 127.0.0.1:55432:5432 --tmpfs /var/lib/postgresql/data:rw \
  -e POSTGRES_PASSWORD=local-demo-only postgres:17
for i in {1..30}; do
  docker exec agent-lab-pg pg_isready -h 127.0.0.1 -U postgres && break
  sleep 1
done
docker exec agent-lab-pg pg_isready -h 127.0.0.1 -U postgres
export AGENT_TEST_DATABASE_URL='postgres://postgres:local-demo-only@127.0.0.1:55432/postgres?sslmode=disable'
sudo -v
make agent-demo
```

首次下载需要访问 Go 模块源和锁定的 Profile 归档。离线预备方法见[面试演示](interview-demo.md)。脚本构建 CLI 和 Profile Bundle，在临时命名空间中启动 PostgreSQL 客户端、Control Plane、独立的 HTTPS Worker 接口、非特权 Worker 和 root Supervisor。模型模拟器仅监听 loopback，不需要真实模型凭据。

1. 打开终端中 `AGENT_CONSOLE_URL=` 后的地址。浏览器在另一台机器时，用 SSH 本地转发将该端口转到虚拟机的 127.0.0.1。保持 Operator 端口仅本地可达。
2. 点「新建会话」，发送 `[23,-9,18,7]`。第一步通过 stdin 读入数组，用独占创建模式写入 `numbers.json`，stdout 为元素个数。第二步从同一 Workspace 读取该文件求和，最终显示 39。展开执行记录可对照源码、退出码、输出和耗时。
3. 在同一会话发送 `[-24,5,-3]`。第一步出现「收到执行结果」后刷新。确认历史中的 39 仍在，第二次回答为 −22。新 Run 会得到新的 Sandbox，所以同名文件可以再次独占创建。
4. 再发一组，在模型等待下一步时点「取消任务」，刷新后确认状态仍为「已取消」。可直接提交替代任务。要同时观察多个任务，可在新会话中发送另一组数据。
5. 演示结束后在启动终端按 Enter。演示最多运行 30 分钟，退出时清理本次数据库和角色。只在上面由你创建了演示数据库容器时执行 `docker stop agent-lab-pg`。

这个演示只识别 JSON 整数数组。模拟器只根据工具回传的 stdout 生成最终回答，没有求和逻辑。测试另外用 Go 遍历输入计算期望值。

## 可重复的验收

保留上述测试数据库和环境变量。以下命令分别验证普通测试、迁移、API、真实 Linux 进程链路和浏览器交互。

```bash
make check
make test-migrations test-worker-api
go test -race ./tests -run '^(TestModelAdapter|TestOperator)' -count=1
sudo -v && make test-worker-execution
sudo -v && make test-agent-browser
```

最后一条需要匹配的 Chrome 和 ChromeDriver、curl 以及普通用户环境。ChromeDriver 在外层以普通用户运行。测试用浏览器按键、发送按钮、刷新和取消按钮完成两组输入与第三次取消。成功标志为 `AGENT_CONSOLE_BROWSER_VERIFIED`。Worker 联合测试沿用 `T24_WORKER_EXECUTION_PASS`，完整清单包含 Agent Run 测试。日志位于 `.cache/worker-acceptance/` 下每次新建的目录。容量测试中的第三个 Run 明确等待前两个 Run 释放槽位，吞吐包含人为同步等待。冷启动时间仅计已安装 Profile 上首次 CreateSandbox RPC，不包含下载、构建和安装。

浏览器验收还会在标签页 A 读取 Run 和消息之间，从标签页 B 提交任务。A 要能显示记录并取消任务，B 刷新后不能恢复废弃预览。等待 Worker 时会主动断开一次 SSE，核对重连游标和静默期间的状态。

预算验收在同一个 Sandbox 连续执行正常退出、非零退出、超时三轮。总额固定为 1.2 秒。查看日志中的 `wall`、`CPU`、`throttled`，可区分模型等待、实际执行和限流。解释器启动和异常处理占用执行时间。建议使用原生 Linux 或硬件加速虚拟机。纯软件模拟可能提前耗尽预算，此时验收应报告失败。

## 接入常驻 Control Plane

临时演示使用一次性数据库。要保留跨进程历史，请使用自己的普通 PostgreSQL 数据库、持久 Worker 凭据和受信任的模型服务，在不同进程环境中配置。不要把管理员测试连接交给常驻服务。

```bash
mkdir -p bin
for tool in agentctl control-plane worker profile-bundle sandboxd; do
  go build -o "bin/$tool" "./cmd/$tool"
done
# 在 Control Plane 的私有环境中注入 AGENT_DATABASE_URL 和模型配置后运行
bin/agentctl migrate
bin/agentctl migrate --status
bin/control-plane --listen 127.0.0.1:8443 \
  --tls-cert /etc/agent/control-plane.crt --tls-key /etc/agent/control-plane.key \
  --operator-listen 127.0.0.1:8080 --run-execution-budget=10m
```

- `AGENT_MODEL_BASE_URL` 填提供方指定的完整兼容路径，通常以 `/v1` 结尾。适配器追加 `/chat/completions`。用 `AGENT_MODEL_NAME` 指定模型，`AGENT_MODEL_CREDENTIAL` 仅注入 Control Plane。远端要求 HTTPS 和凭据。服务须支持[这一组请求、SSE 和工具协议](openai-compatible-v1.md)。
- 按 [Profile Bundle](profile-bundle-v1.md) 构建、校验并安装 `python-data-v1`，按 [Supervisor 协议](sandbox-supervisor-protocol-v1.md) 设置专用 socket 目录、运行时根、cgroup 和两组 subordinate ID。按 [Worker API](worker-api-v1.md) 签发凭据、部署受限文件并以非特权账户启动 Worker。Control Plane 和 Worker 的 TLS 地址必须与证书匹配。所有二进制应来自同一版本。
- 打开 `http://127.0.0.1:8080/`，可以请求模型先把输入保存为文件，再用下一次 Python 调用读取并计算。真实模型决定是否调用工具。控制台同源访问[Operator API](operator-api-v1.md)，不能动态设置提供方或密钥。
- 暂停 Worker 后，已生成的调用保留在 PostgreSQL 队列。重新启动 Worker 后会领取等待的首步。运行中的 Sandbox 只有原 Worker 在恢复窗口内且 Init 仍存活时才能恢复。失去原 Sandbox 时以 `worker_lost` 结束，需要重新提交。请勿把进程重启等同于网络重连。

## 代码阅读顺序

从 `internal/operator/runs.go` 的提交事务和事件游标开始，沿 `loop.go` 的模型决策、`python.go` 的参数解析、`steps.go` 的派发与回传，进入 `internal/executionqueue/continuation.go` 的同一槽位交接。Worker 用 `runStep` 复用一个 Sandbox，Supervisor 为每次执行创建独立子 cgroup。结果确认后，Supervisor 释放已持久化的快照并保留执行 ID，未确认的快照仍可读取。执行结束时先回收进程，再保留 Workspace 供下一步使用。最终回答、失败和取消都会关闭后续派发。只有确认本地销毁后才能真正释放槽位。

从旧版本升级时请排空未结束的 Run，执行迁移至版本 11，并使用同版 Control Plane、Worker 和 Supervisor。

当前版本保留最近 64 条、合计至多 96 KiB 的消息上下文，以及活跃 Run 的决策和有界结果。历史消息仍可通过 API 读取。长历史摘要、Conversation 附件授权与上传、Run Artifact 下载和持久化策略另有任务。当前只做附件 ID 格式校验，非空附件列表不会派发。模型也不能修改 Profile、网络、身份、挂载、环境变量或资源预算。
