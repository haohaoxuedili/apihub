# API 聚合台（apihub）

一个只做三件事的 API 网关：**转发调用、渠道故障转移、日志与统计**。
单二进制、内嵌控制台、SQLite 存储，不需要 Node 运行时，也不需要外部数据库。

- 后端：Go 1.27+（`net/http` + `modernc.org/sqlite`，纯 Go，无 CGO）
- 前端：服务端模板 + 原生 JS/CSS，无 CDN、无构建步骤
- 协议：OpenAI 兼容 JSON 接口，支持 SSE 流式透传
- 规模：约 2.9k 行 Go + 1.4k 行前端（含模板与样式），14 MB 单文件

```
客户端 ──Bearer──► apihub :8080 ──► 渠道 A（优先级 10）
                       │           渠道 B（优先级 20）
                       │           渠道 C（优先级 30）
                       └── SQLite：渠道 / 日志 / 统计 / 密钥
```

## 目录

- [功能](#功能)
- [快速开始](#快速开始)
- [渠道与路由](#渠道与路由)
- [故障转移](#故障转移)
- [日志与统计](#日志与统计)
- [配置项](#配置项)
- [调用接口](#调用接口)
- [部署](#部署)
- [运维](#运维)
- [常见问题](#常见问题)
- [开发与测试](#开发与测试)
- [安全说明](#安全说明)
- [许可证](#许可证)

更多文档：[接口文档](docs/api.md) · [运维手册](docs/operations.md)

## 功能

| 模块 | 能力 |
| --- | --- |
| 渠道 | 增删改查；每个渠道独立配置 Base URL、API Key、模型名、上游模型 ID、优先级、权重、备注 |
| 路由 | 按优先级升序；同优先级按权重降序；单次请求最多尝试 N 个渠道 |
| 自动切换 | 429 / 5xx / 连接失败 / 超时等可自愈错误，连续 2 次自动降级；冷却结束自动恢复 |
| 人工恢复 | 无余额、Key 失效、模型不存在等错误立即停用，必须在 WebUI 点「恢复」 |
| 渠道详情 | 请求数、成功率、Token、平均延迟、趋势图、最近调用、配置查看、连通性测试 |
| 日志 | 渠道 / 时间 / 结果 / 模型 / 密钥 / 请求 ID 筛选；区分最终请求与重试尝试；CSV 导出 |
| 统计 | 请求数、成功率、Token 总量、平均延迟、失败数、自动切换次数、失败原因 Top |
| 流式 | SSE 原样透传；自动补 `stream_options.include_usage` 并解析流内 usage |
| 鉴权 | 管理员密码（bcrypt）+ HMAC 会话；接入密钥可多枚、可停用 |

## 快速开始

### 二进制

```bash
go build -o apihub .
./apihub -addr :8080 -data ./data
```

### Docker

```bash
docker compose up -d --build
```

### 初始化

打开 `http://服务器:8080`：

1. 首次访问进入初始化页，设置管理员密码（≥ 8 位）；
2. 系统生成第一枚接入密钥（**只展示一次**）；
3. 进入「渠道」添加上游，再「设置」里确认接入密钥；
4. 用该密钥调用 `/v1/chat/completions`。

> 初始化接口在密码设置完成前对所有人开放，部署后请立即完成初始化。

## 渠道与路由

一个渠道 = 一个上游地址 + 一个 Key + 一个模型。客户端请求的 `model` 决定路由：

- `模型名`：客户端调用的名字，也是路由键；
- `上游模型 ID`：转发给上游时替换的 `model`，留空则与模型名相同。

适合“同一个模型名，多个上游中转”的场景。优先级数字越小越先调用；同优先级按权重从高到低，
权重相同按创建顺序。请求体内的 `model` 会被改写为上游模型 ID，响应里的模型名保持上游原样。

## 故障转移

```
                 成功（连续失败归零）
        ┌──────────────────────────────┐
        ▼                              │
     active ──可自愈错误 ×N（默认 2）──► auto_down ──冷却到期（默认 60s）──► active
        │                                                        ▲
        └──需人工错误──────────────────► manual_down ──点「恢复」─┘
```

| 上游表现 | 判定 | 本次请求 | 渠道状态 |
| --- | --- | --- | --- |
| 连接失败、DNS 失败、超时、408/409/425 | 可自愈 | 立即切下一渠道 | 连续失败 +1 |
| 429、500/502/503/504、52x、529，正文含 rate limit / overloaded / 超时 | 可自愈 | 立即切下一渠道 | 连续失败 +1 |
| 401/402/403/404 | 需人工 | 立即切下一渠道 | 立刻 `manual_down` |
| 正文含 `insufficient_quota`、余额不足、额度不足、invalid api key、model not found | 需人工 | 立即切下一渠道 | 立刻 `manual_down` |
| 200 但正文是错误对象（部分中转站行为） | 按正文 | 未写客户端前切下一渠道 | 同上 |
| 其他 4xx（请求本身有问题） | 客户端错误 | 原样返回上游响应 | 不计失败 |
| 2xx 且已开始输出 | 成功 | 直接透传 | 失败归零 |

要点：

- 切换发生在**同一次请求**内，客户端通常拿到的是兜底渠道的成功结果；
- 只有当一条渠道连续失败达到阈值时才标记 `auto_down`，隔离期间该渠道不再被选中；
- `auto_down` 冷却结束自动回到候选，失败计数保留（半开探测）：再次失败会立刻重新降级；
- `manual_down` 不会被冷却、重启或成功的其他请求拉起，只能人工点「恢复」；
- 流式请求一旦开始向客户端输出，就不再切换，中断只记日志。

## 日志与统计

每条**尝试**写一行日志；每条客户端请求有且只有一行 `final=1`：

| 字段 | 说明 |
| --- | --- |
| `final` | 该请求的最终结果；被切换掉的中间尝试为 0 |
| `ok` | 本次尝试是否成功 |
| `status_code` | 上游 HTTP 状态码，网络错误记为 502 |
| `prompt/completion/total_tokens` | 上游返回的 usage，缺失记 0（不估算） |
| `latency_ms` / `first_byte_ms` | 总耗时 / 首字节耗时（流式） |
| `request_id` | 网关生成的 16 位十六进制，同时通过 `X-Request-Id` 返回 |

- 概览的请求数、成功率、Token 只统计 `final=1`；「自动切换次数」统计 `final=0` 的行。
- 渠道详情的请求数按**尝试次数**统计，成功率 = 成功尝试 / 总尝试，反映渠道自身健康度。
- 日志按浏览器本地时区展示，数据库存 Unix 秒；CSV 导出带 BOM，可直接用 Excel 打开。

## 配置项

「设置」页修改，即时生效（超时类参数对下一个请求生效）：

| 键 | 默认 | 说明 |
| --- | --- | --- |
| `site_name` | API 聚合台 | 侧栏与控制台标题 |
| `fail_threshold` | 2 | 连续失败多少次自动降级（1–10） |
| `cooldown_seconds` | 60 | 自动降级冷却时间（5–3600） |
| `max_attempts` | 5 | 单次请求最多尝试渠道数（1–20） |
| `request_timeout_seconds` | 300 | 非流式请求总超时（10–3600） |
| `stream_timeout_seconds` | 600 | 流式请求总超时（10–7200） |
| `log_retention_days` | 30 | 日志保留天数，每小时清理一次（1–3650） |

## 调用接口

鉴权：`Authorization: Bearer <接入密钥>`（也接受 `x-api-key`）。

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| POST | `/v1/chat/completions` | 对话，支持 `stream` |
| POST | `/v1/completions` | 文本补全 |
| POST | `/v1/embeddings` | 向量 |
| POST | `/v1/responses` | Responses API（JSON） |
| GET | `/v1/models` | 聚合当前可用渠道的模型列表 |

其他 `/v1/*` JSON 接口会按请求体的 `model` 字段原样转发。目前**只接受 JSON 请求体**，
multipart 上传（图片/音频/文件）返回 415。

```bash
curl http://127.0.0.1:8080/v1/chat/completions \
  -H "Authorization: Bearer $API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"gpt-4o-mini","messages":[{"role":"user","content":"你好"}]}'
```

```python
from openai import OpenAI

client = OpenAI(base_url="http://127.0.0.1:8080/v1", api_key="<接入密钥>")
print(client.chat.completions.create(
    model="gpt-4o-mini",
    messages=[{"role": "user", "content": "你好"}],
).choices[0].message.content)
```

响应头：

- `X-Request-Id`：本次请求 ID，对应日志里的 `request_id`；
- `X-Apihub-Channel`：实际处理请求的渠道 ID。

错误响应为 OpenAI 风格：

```json
{"error": {"message": "no available channel for model gpt-4o", "type": "apihub_error", "code": "no_channel"}}
```

## 部署

### 反向代理（必须关闭 SSE 缓冲）

```nginx
location / {
    proxy_pass http://127.0.0.1:8080;
    proxy_http_version 1.1;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto $scheme;

    # 流式输出
    proxy_buffering off;
    proxy_cache off;
    proxy_read_timeout 600s;
    proxy_send_timeout 600s;
}
```

### systemd

```ini
[Unit]
Description=apihub API gateway
After=network-online.target

[Service]
ExecStart=/opt/apihub/apihub -addr 127.0.0.1:8080 -data /opt/apihub/data
WorkingDirectory=/opt/apihub
Restart=always
RestartSec=3
DynamicUser=yes
StateDirectory=apihub

[Install]
WantedBy=multi-user.target
```

### Docker

`docker-compose.yml` 把 `./data` 挂到容器 `/data`，升级只需换镜像并重建容器。

## 运维

- **健康检查**：`GET /healthz`（会 ping 数据库），返回 `{"ok":true}` 或 503。
- **备份**：停止服务后复制 `data/apihub.db`；运行中备份用 `sqlite3 data/apihub.db ".backup /backup/apihub.db"`。
- **升级**：替换二进制 → 重启；数据库结构在启动时自动迁移，可重复执行。
- **日志膨胀**：`log_retention_days` 控制保留天数；删表后 SQLite 会复用空闲页，文件不会自动缩小，需要时执行 `VACUUM`。
- **迁移机器**：整个 `data/` 目录搬走即可，渠道、密钥、日志、设置都在里面。

## 常见问题

| 现象 | 原因与处理 |
| --- | --- |
| 打开就是登录页，没有初始化 | 已经初始化过；忘记密码可删除数据库 `settings` 表中的 `admin_password_hash` 后重启 |
| 调用返回 401 `invalid_api_key` | 接入密钥错误或被停用；到「设置 → 接入密钥」核对 |
| 调用返回 503 `no_channel` | 没有该模型的渠道，或该模型的渠道全部是 `manual_down`；到「渠道」检查 |
| 上游 200 但客户端报错 | 上游返回了错误对象，网关按失败处理并切换；详情见日志的 `err` |
| 流式输出被“攒”到一起 | 反向代理开了缓冲；按上面的 nginx 配置关掉 `proxy_buffering` |
| Token 统计为 0 | 上游没有返回 `usage`；网关不估算 Token |
| 改了优先级没变化 | 只影响同 `模型名` 的渠道；确认渠道的模型名与客户端一致 |
| 渠道一直“需手动恢复” | 这是设计行为：无余额 / Key 失效不允许自动重试，请处理上游后点「恢复」 |

## 开发与测试

```bash
go build -o apihub .          # 构建
go vet ./... && go test ./... # 单元测试（错误分类、URL 拼接、CSV 转义、状态机）
python3 e2e/e2e.py            # 33 项端到端断言（真实 mock 上游）
cd e2e/ui && npm install && node ui_test.mjs   # 18 项界面渲染断言（jsdom）
```

目录：

```
main.go                     启动、优雅退出、冷却恢复、日志清理
internal/store/             SQLite 结构、渠道 / 日志 / 统计 / 密钥
internal/server/server.go   路由、会话、CSRF、模板与静态资源
internal/server/relay.go    /v1 转发、错误分类、故障转移、SSE 透传
internal/server/api.go      管理 API
internal/server/web/        模板 + CSS + 前端脚本（内嵌）
e2e/                        mock 上游 + 端到端 / 界面测试
docs/                       接口文档、运维手册
```

## 安全说明

- 管理员密码 bcrypt 存储；会话 Cookie 为 HttpOnly + SameSite=Lax，HTTPS 下自动加 Secure。
- 管理接口写操作要求 `X-Apihub-CSRF: 1`，并校验同源 Origin；页面启用 CSP。
- 登录失败按 IP 限速（10 分钟 12 次）；修改密码会轮换会话签名密钥。
- 渠道 Key 在列表接口中脱敏，只有渠道详情接口返回明文；数据库内为明文存储，请限制 `data/` 权限并加密备份。
- 对外部署请置于 HTTPS 之后，不要把 `data/` 放进任何静态目录。

## 许可证

[MIT](./LICENSE)。

面向公众提供生成式 AI 服务或 API 转售时，运营者需自行完成备案、内容安全、实名、日志留存、
税务与上游授权等合规义务。本项目只提供技术实现，不构成合规意见。
