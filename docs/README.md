# Cognik 开发与设计导航

从 [产品需求](PRD.md) 确认用户要完成什么，再按 [领域术语](GLOSSARY.md) 确认概念。开发进度查 [GitHub Issues](https://github.com/int2t05/Cognik/issues)，[TODO](TODO.md) 只做导航。

| 要解决的问题 | 首先阅读 | 变更时维护 |
| --- | --- | --- |
| 系统现在怎样运行 | [架构与配置](TECH.md)、[业务流程](FLOW.md)、[对外 API](API.md) | 运行行为发生变化时，同一 PR 更新对应章节 |
| 重构遵循哪些约束 | [架构与决策索引](architecture/README.md)、[ADR](adr/README.md) | 改变数据权威、模块方向或兼容性时，记录原因、备选、迁移及回退 |
| 谁决定业务状态 | [领域职责](domains/README.md)、[执行与检索引擎](engines/README.md) | 调整状态、权限、失败语义时同步更新验收场景 |
| 前后端、模块和后台任务如何通信 | [契约](contracts/README.md)、[会话 OpenAPI](contracts/openapi.yaml) | 先评审契约差异，再改消费方与提供方 |
| 如何存储、升级和同步 Markdown | [数据与迁移](data/README.md)、[文件夹同步](engines/markdown-sync.md) | 明确版本、冲突、恢复和数据回退 |
| 一个人或多个代理怎样交付 | [开发工作流](engineering/workflow.md)、[回归验收](engineering/testing.md) | Issue 明确范围，PR 提交证据，按 [合并条件](../AGENTS.md#合并条件) 分级处理 |
| 如何部署、度量与排查 | [部署](../deploy/README.md)、[容量与验收](CAPACITY.md) | 记录环境、样本、失败与测量方法 |

## 如何阅读状态

**现状**可从主分支源码或测试核对。**目标**是设计约束，不能据此承诺功能已经交付。**提案**有待维护者审查。**待决**表示仍需选择，实施者应在对应 Issue 中给出证据、影响和建议。

新设计与现有实现不一致时，先核对当前公开行为并补回归。变更公开行为须在 PR 明确说明兼容、迁移及回退。具体进度与待办只更新 GitHub，长期产品方向见 [路线图](ROADMAP.md)。
