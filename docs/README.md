# Cognik

Cognik 让个人和团队在自己的环境中管理知识、核对回答依据，并把缺失或过时的内容送回复核。

## 产品与系统设计

| 入口 | 解决的问题 |
| --- | --- |
| [PRD](PRD.md) | 谁使用产品，能完成什么，哪些事情必须由人决定 |
| [TECH](TECH.md) | 模块如何分工，数据由谁持有，前后端怎样扩展 |
| [API](API.md) | 调用方可以依赖哪些授权、错误和恢复语义 |
| [FLOW](FLOW.md) | 一次操作怎样完成，失败、并发和重启时如何处理 |

以上四篇描述新主线目标，尚未全部实现。具体取舍见 [ADR](adr/README.md)，名词以[领域术语](GLOSSARY.md)为准。[产品路线](ROADMAP.md)说明能力如何演进，[GitHub Epic](https://github.com/int2t05/Cognik/issues/16)管理阶段规格、依赖和进度。

## 开发与运行

- 对照当前实现查[配置与组件](runtime/TECH.md)、[接口明细](runtime/API.md)、[运行流程](runtime/FLOW.md)。换代前的[会话契约](contracts/openapi.yaml)仅覆盖详情与恢复。
- 开发前读[协作流程](engineering/workflow.md)，提交前按[验收指南](engineering/testing.md)复验。
- 部署查[环境说明](../deploy/README.md)，实际测量查[容量记录](CAPACITY.md)。
