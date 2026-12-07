# 项目图例

本目录是 `baidupcs-fuse` 的 SVG 图例，覆盖架构、包依赖、读/写时序、读缓存流程与写句柄状态机。  
SVG 为文档交付物；可编辑的 HTML 源文件在 [`src/`](src/)。

| 图例 | 内容 | 源文件 |
|---|---|---|
| [`architecture.svg`](architecture.svg) | 架构总览：CLI → FUSE → CloudFS → adapter → 百度 API/CDN | [`src/architecture.html`](src/architecture.html) |
| [`layers.svg`](layers.svg) | 包依赖分层：从 `cmd/bdfs` 到 `BaiduPCS-Go` | [`src/layers.html`](src/layers.html) |
| [`read-path-sequence.svg`](read-path-sequence.svg) | 读路径时序：缓存未命中 → Range GET → 写回缓存 | [`src/read-path-sequence.html`](src/read-path-sequence.html) |
| [`write-path-sequence.svg`](write-path-sequence.svg) | 写路径时序：staging → 秒传/分片 → CreateSuperFile | [`src/write-path-sequence.html`](src/write-path-sequence.html) |
| [`read-cache-flowchart.svg`](read-cache-flowchart.svg) | 读缓存决策：内存块 / 磁盘 / 远端回源 | [`src/read-cache-flowchart.html`](src/read-cache-flowchart.html) |
| [`write-state-machine.svg`](write-state-machine.svg) | 写句柄状态机：打开 → 可写 → 提交 → 关闭/失败 | [`src/write-state-machine.html`](src/write-state-machine.html) |

## 架构总览

![架构总览](architecture.svg)

## 包依赖分层

![包依赖分层](layers.svg)

## 读路径时序

![读路径时序](read-path-sequence.svg)

## 写路径时序

![写路径时序](write-path-sequence.svg)

## 读缓存决策流程

![读缓存决策流程](read-cache-flowchart.svg)

## 写句柄状态机

![写句柄状态机](write-state-machine.svg)
