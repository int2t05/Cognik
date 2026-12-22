# 0003 Obsidian Vault 双向同步

> 以下为旧版单目录实现。新目标允许多来源，按 [流程](../FLOW.md) 授权和对账。外部指令信任见 [0016](0016-models.md)。

[系统设计](../TECH.md) · [业务流程：双向同步](../runtime/FLOW.md#vault) · [知识库接口](../runtime/API.md#知识库接口)

[Vault](https://obsidian.md/help/Files+and+folders/Manage+vaults) 是 Obsidian 管理的笔记目录。一个服务实例绑定一个个人库，同一目录只运行一个同步实例；先使用副本，以普通 Linux 账号运行。容器部署时使用[绑定挂载](https://docs.docker.com/engine/storage/bind-mounts/)后的容器内路径。

## 配置

| 环境变量 | 含义 |
| --- | --- |
| `COGNIK_VAULT_ROOT` | 根目录绝对路径。留空关闭同步 |
| `COGNIK_VAULT_USER_ID` | 所有者账号 ID |
| `COGNIK_VAULT_KB_ID` | 同一账号的个人库 ID |
| `COGNIK_VAULT_WRITE` | 设为 `1` 才允许写回，文件系统须支持硬链接 |
| `COGNIK_VAULT_AGENTS` | 设为 `1` 允许将根目录 `AGENTS.md` 作为个人偏好发给对应会话模型，上限 8 KiB |

## 扫描与映射

重启服务后首次扫描，此后每 30 秒对账，每轮限时 25 秒。通过 [os.OpenRoot](https://pkg.go.dev/os#OpenRoot) 限制文件访问范围，跳过隐藏路径、符号链接和 `AGENTS.md`。每篇 [Markdown](https://spec.commonmark.org/) 最多 1 MiB，正文包含文件开头的元数据区（frontmatter）。

`vault_links` 按相对路径关联文章，保存内容的 [SHA-256](https://en.wikipedia.org/wiki/SHA-2) 摘要和版本。未改动的笔记不重复读取数据库正文。首次导入用文件名作标题，新导出文件名为 `Cognik-文章ID.md`。重命名不自动合并，删除不跨端传播。

## 冲突与中断恢复

冲突判断与写入方向见[业务流程](../runtime/FLOW.md#vault)：

- 根据日志中的文章 ID 读取远端版本，与本地文件比较；合并后带最新 `version` 提交正文，并将同一内容写回本地，下次扫描确认一致后更新基线。
- 写入时临时文件完成后，原文件移至 `.pending` 路径，新文件用硬链接占位，避免覆盖编辑器同时创建的文件。恢复只补空缺路径，旧内容保留在 `.cognik-*.bak`。
- 首次导出以空基线标记，允许补写。

实现入口位于 [vault.go](../../server/internal/domain/knowledge/vault.go)，个人库笔记与附件接口见[知识库接口](../runtime/API.md#知识库接口)。
