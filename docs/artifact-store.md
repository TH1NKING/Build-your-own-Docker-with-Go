# T16 · 本地 ArtifactStore

[任务 #22](https://github.com/TH1NKING/Build-your-own-Docker-with-Go/issues/22) 为开发环境提供一个独立的文件存储接口。普通测试使用临时目录，无需 PostgreSQL、模型服务或 OSS 账户。相关决策见 [ADR-0006](adr/0006-tier-file-persistence-by-domain-lifetime.md)、[ADR-0007](adr/0007-use-oss-for-production-artifact-storage.md) 和 [ADR-0034](adr/0034-protect-durable-data-with-retention-and-admission-controls.md)。

## 调用约定

控制平面在受信目录上调用 `artifactstore.OpenLocal(dir)`，所有调用结束后关闭返回的 `Local`。用独立的空目录，建议 Linux 模式 `0700`。目录应位于 Sandbox 及其挂载范围之外。Linux 会拒绝当前进程不拥有、组可写或其他人可写的目录。根目录末级必须是真实目录。配置路径及父目录由部署者控制，禁止其他程序直接修改已发布文件。

[Store](../internal/artifactstore/store.go) 的键由命名空间、作用域和对象 ID 组成。两个 ID 均匹配 `^[a-z0-9][a-z0-9_-]{0,63}$`，不使用原始文件名或模型声明的输出路径。调用方负责校验归属并分配 ID。

| Namespace | ScopeID | ID | 生命周期由谁决定 |
|---|---|---|---|
| `Attachment` | Conversation ID | 附件 ID | 会话管理 |
| `RunArtifact` | Agent Run ID | 产物 ID | 产物保留与提升流程 |

内容相同也可以有不同的键。删除一份临时产物不会影响其他键下的文件。这里没有按摘要共享对象的引用计数。

| 操作 | 行为 |
|---|---|
| `Put(ctx, key, want, src)` | 调用方提供字节数和 64 位小写十六进制 SHA-256。校验完整输入，首次成功发布后不可覆盖。同键同内容重试成功，不同内容冲突。调用方关闭输入流。 |
| `Open(ctx, key)` | 校验键、长度和内容摘要后返回读取器与元数据。调用方在读完后关闭读取器。 |
| `Stat(ctx, key)` | 返回校验过的大小和摘要。当前本地实现会扫描完整内容。 |
| `Delete(ctx, key)` | 删除一个对象。重复删除成功。已损坏的普通文件可以显式删除。 |

使用 `errors.Is` 判断错误。无效键或声明返回 `fs.ErrInvalid`，读取不存在的对象返回 `fs.ErrNotExist`。内容与声明不一致或发现存储损坏返回 `artifactstore.ErrIntegrity`。同键已有另一份合法内容返回 `artifactstore.ErrConflict`。底层读写错误向调用方传递，请在对外 API 处转换为合适的错误信息。

写入最多消费声明大小再加一个字节，借此区分完整输入和超长输入。收到足够字节后仍需确认 EOF。调用时和读取分块之间检查上下文，在最终发布前再检查一次。读取器存活期间需保持上下文有效。调用方应为可能无限阻塞的外部输入设置超时或在取消时关闭它，通用 `io.Reader` 无法被强制打断。

## 原子性和恢复

[本地适配器](../internal/artifactstore/local.go) 在 `os.Root` 下用独占创建的临时文件保存键的 SHA-256、8 字节大端长度、内容的 SHA-256 与原始字节。键摘要使意外串换文件也能被发现。校验通过并同步、关闭文件后，用同目录硬链接创建最终名称。已有名称不会被替换。并发写入者核验已有内容决定是重试还是冲突。如果该对象恰好被删除，则重新竞争发布。显式删除后可以再次使用同一键。

读取校验与返回数据共用同一个已打开的文件描述符。在 Linux 上，即便读取期间发生删除并重新发布，已打开的读取器仍读到原内容。本地存储需要支持硬链接。读取先完整校验一遍，再向调用者流式提供字节，以额外的读取开销换取损坏内容不提前交付。摘要可以检测损坏，无法防止掌握存储目录写权限的程序同时篡改数据和校验值。

正常错误、取消、冲突都会清理本次临时文件。Linux 对每个在途写入持有目录共享锁，打开存储时只在能取得非阻塞独占锁的情况下回收进程崩溃留下的临时文件。存在活跃上传时会推迟到下次打开。名称前缀 `.artifact-put-` 留给存储器使用。发布和删除在 Linux 上同步目录。发布后若清理或同步失败，操作会报告错误，此时完整对象可能已经可见，应以相同键和内容重试。其他平台不提供 Linux 的目录同步和崩溃残留自动回收保证。强制终止进程测试不等同于断电测试。

## 验证

从仓库根目录运行以下命令。

```bash
go test ./tests -run '^TestArtifactStore' -count=1 -v
go test -race ./tests -run '^TestArtifactStore' -count=3
make check
```

[共享契约测试](../tests/artifact_store_test.go) 通过工厂绑定隔离的存储实现，使用公开接口检查结果。后续 OSS 适配器可以用独立测试前缀复用同一套契约。[文件损坏与跨实例测试](../tests/artifact_store_local_test.go)、[子进程中断测试](../tests/artifact_store_process_test.go) 和 [Linux 文件系统测试](../tests/artifact_store_linux_test.go) 单独验证本地行为。

T16 只提供对象读写和完整性检查。当前没有新增 Web 路由或数据库迁移。上传下载、会话授权、附件暂存和产物提升由 T36–T38 接入。过期、安装级配额和生产 OSS 适配器属于后续任务。应用层需要在写入前执行相应的预算检查，声明长度本身不构成上传配额。
