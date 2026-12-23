# 0018 构建与同源部署

已采纳 · [决策索引](README.md) · 新架构目标

## 背景与取舍

独立前端进程增加部署和版本错配风险。保留一个 Go Module 与一个 npm 应用，Go embed 打包 Vite 静态资源，单应用实例配 PostgreSQL，迁移单独执行。

## 决策

开发使用 Vite 代理及 HMR，正式环境同源 HTTPS，可外接 TLS 代理。静态路由回退不截获 API 或 SSE，避免代理缓冲和陈旧入口。实例支持多用户与多订阅，并发有界，跨节点接管暂缓。

根目录 architecture、contracts、database 分管约束、契约和迁移，server、web 分管应用，deploy 负责环境与监控，tools 放跨平台工具。Makefile 统一入口，固定生成器、容器与依赖锁，doctor 校验工具、端口、配置及隔离。默认无需 Node 生产进程、Redis 或独立向量服务。

## 验收与回退

独立 Linux 环境验证静态深链、缓存换版、同源 Cookie、SSE、停机和恢复。回退整套前后端产物，校验数据库兼容与配置。已发生不兼容写入先停写对账。
