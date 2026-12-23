# 系统架构

Cognik 在同仓新主线上建立模块化单体。[换代决策](adr/0005-rebuild.md) 保留旧版独立参考。新系统从空库初始化，不承诺直接读取旧数据。已运行实现查 [Runtime](runtime/TECH.md)。

## 应用与依赖

Go 应用同源提供 React 静态资源、HTTP 与 SSE。路由组合功能模块，模块管理业务交互，通用层提供传输、解码和基础组件。服务端历史与生成中的回复分别管理，按主体和空间隔离。详见[前端](adr/0010-web.md)与[工作台](adr/0011-workbench.md)。

入口调用应用用例，领域决定合法状态，适配器连接外部设施。模块持有数据和公开命令，工作流编排跨域动作，引擎提供算法，启动入口显式注入并负责关闭。见[写入方地图](adr/0004-module-boundaries.md)、[依赖治理](adr/0007-modules.md)和[装配](adr/0009-lifecycle.md)。

## 数据与访问

Identity 识别账号，Workspace 管空间与成员，Access 判断操作权限。私人会话同时受账号和空间约束，管理员无默认读取权。授权覆盖查询、下载、生成、工具、恢复及提交。每次外发按服务和数据范围检查。

PostgreSQL 按模块持有结构化状态，文件经存储适配器管理，外部目录可作为原始来源。Conversation 拥有轮次、队列、消息与订阅顺序。Agent 拥有执行、工具回执和检查点。Memory 管个人记忆。详见[数据库](adr/0006-postgres-migrations.md)、[事务与隔离](adr/0008-storage.md)及[身份](adr/0013-identity.md)。

## 知识与执行

Knowledge 持有版本和发布权。摄取按来源版本解析，索引代次绑定内容与模型配置。检索先限定可见范围，支持[纯文本与混合检索](adr/0002-text-retrieval.md)。Evolution 管证据与候选，Ticket 管人工处理。两者独立启停。

基础部署支持单实例多用户。可选能力故障不阻断无关路径。见[模型与隐私](adr/0016-models.md)、[交付](adr/0018-delivery.md)和[验收](adr/0017-verification.md)。
