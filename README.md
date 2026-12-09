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
| 模型 | 对外只暴露一个模型 ID，客户端不感知上游差异；每个渠道填自己的上游模型名 |
| 渠道 | 右上角弹窗添加（模型 ID / URL / Key），默认排在最后；左侧 ▲▼ 调序，删除与调序点「保存更改」才落库 |
| 路由 | 自动模式按顺序调用；同一请求内逐级回退，最多尝试 N 个渠道 |
| 自动切换 | 429 / 5xx / 连接失败 / 超时连续 2 次降级；网关静默 15 分钟后按优先级放回一条重试，再失败 2 次继续降级 |
| 手动模式 | 固定走选定渠道，报错直接返回，不切换、不改渠道健康状态 |
| 人工恢复 | 无余额、Key 失效、模型不存在等错误立即停用，必须在 WebUI 点「恢复」 |
| 邮件提醒 | 渠道余额不足被停用时，通过 SMTP 发送告警（同渠道 1 小时最多一封） |
| 渠道详情 | 请求数、成功率、Token、平均延迟、趋势图、最近调用、配置查看、真实调用测试（max_tokens=1） |
| 日志 | 渠道 / 时间 / 结果 / 模型 / 密钥 / 请求 ID 筛选；区分最终请求与重试尝试；CSV 导出 |
| 仪表盘 | 当前并发、当前 RPM / TPM、区间请求与 Token、成功率、延迟；1h–30d 或按日期筛选，无图表 |
| 流式 | SSE 原样透传；自动补 `stream_options.include_usage` 并解析流内 usage |
| 鉴权 | 管理员密码（bcrypt）+ HMAC 会话；接入密钥可多枚、可停用 |
| 管理 API | 用管理 Token（`Authorization: Bearer sk-admin-…`）在脚本里调用全部控制台接口：渠道增删改、状态恢复/停用、优先级排序、密钥、日志与 CSV、设置、SMTP 测试 |
| 界面 | 深色控制台，适配电脑 / 手机 / 小屏手表；窄屏表格自动变成纵向卡片，导航只留图标 |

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
3. 到「设置」填写**对外模型 ID**（例如 `gpt-4o-mini`），在「渠道」添加上游；
4. 用该密钥调用 `/v1/chat/completions`，`model` 填对外模型 ID。

> 初始化接口在密码设置完成前对所有人开放，部署后请立即完成初始化。

## 渠道与路由

对客户端只暴露一个模型 ID，在「设置 → 对外模型 ID」配置。客户端始终调用这个名字，
网关按渠道顺序选择提供商，并把请求里的 `model` 改写为该渠道的**上游模型 ID**。

一个渠道 = 一个上游地址 + 一个 Key + 一个上游模型名，点右上角「添加提供商」弹窗填写即可：

- `URL`：供应商的接口根地址，填到 `/v1`，`/v1` 可带可不带；
- `Key`：供应商的密钥；
- `模型 ID`：供应商那边的模型名，例如 `deepseek-chat`、`gpt-4o-mini-2024-07-18`；
- `顺序`：新渠道默认排在最后，列表左侧 ▲▼ 上下移动即调整优先级。

调整顺序、删除渠道后必须点右上角「保存更改」才写入数据库；编辑弹窗点「保存」立即生效，直接关闭则放弃修改。
所有改动只影响之后的调用，正在进行的请求继续用原渠道跑完。

因此换供应商、加备用线路都不需要改客户端；`/v1/models` 也只返回那一个模型。
响应里的 `model` 保持上游原样，便于排查是哪家返回的。

> 早期数据里如果渠道填的是客户端模型名、没有上游模型 ID，转发时按该名字直接透传。

## 故障转移

```
自动模式：
  渠道1 ──可自愈错误 ×2──► 跳过，走渠道2 ──► 客户端成功
    ▲                                          │
    │            网关静默 15 分钟（无新请求）    │
    └──────────── 下次请求重新先试渠道1 ◄───────┘
                  再失败 2 次 → 继续降级

需人工错误（无余额 / Key 失效 / 模型不存在）：
  任意渠道 ──► manual_down ──点「恢复」──► 重新参与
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
- 一条渠道连续失败达到阈值（默认 2）后标记 `auto_down`，之后的请求跳过它；
- **静默重试**：只有网关连续 15 分钟没有收到任何请求，下次请求才会把降级渠道放回候选；
  流量一直不断时，会持续使用备用渠道，避免来回切换导致上游 prompt 缓存失效、成本上升；
- 每次静默**只放回优先级最高的一条** `auto_down` 渠道，下次请求就是它的探针：
  成功则继续用它；再失败 2 次则再次降级，等下一次静默再试下一条优先级，如此循环；
- `manual_down` 不受静默影响，也不会被重启拉起，只能人工点「恢复」；
- **手动模式**下只调用指定渠道，报错原样返回，不切换、不改渠道状态，适合临时锁定某家；
- 流式请求一旦开始向客户端输出，就不再切换，中断只记日志。

## 邮件提醒

渠道因**余额不足**被停用时（HTTP 402，或正文含 `insufficient_quota`、`余额不足`、`额度不足` 等），
网关通过 SMTP 发送一封告警邮件，包含渠道名、上游模型、状态码和原始错误。

在「设置 → 邮件提醒」填写服务器、端口、账号、发件人、收件人，选择 STARTTLS（常用 587）或 SSL（常用 465），
点「发送测试邮件」验证。同一渠道 1 小时内最多一封；Key 失效、模型不存在等其他人工错误不发邮件。

SMTP 密码保存在本地数据库中，请限制 `data/` 权限并加密备份。

## 仪表盘

首页只放指标和表格，不画图表：

- **当前并发**：网关正在处理、尚未返回的调用数（实时，不随区间变化）；
- **当前 RPM / TPM**：最近 60 秒的请求数与 Token 数；
- **区间指标**：请求数、成功率、Token 总量、平均延迟、自动切换次数，跟随所选范围；
- 范围可选 1 小时 / 6 小时 / 24 小时（默认）/ 7 天 / 30 天，也可以选起止日期；
- 下方是渠道状态、失败原因 Top 和最近调用，点击渠道进入详情。

渠道详情仍保留 24 小时趋势图，用于排查单个提供商。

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
| `public_model` | 空 | 对外模型 ID；留空则按渠道模型名路由（兼容旧数据） |
| `mode` | auto | `auto` 自动切换 / `manual` 固定渠道 |
| `manual_channel_id` | 0 | 手动模式下使用的渠道 ID |
| `fail_threshold` | 2 | 连续失败多少次自动降级（1–10） |
| `recover_idle_seconds` | 900 | 静默多久后重试主渠道（秒，默认 15 分钟） |
| `max_attempts` | 5 | 单次请求最多尝试渠道数（1–20） |
| `request_timeout_seconds` | 300 | 非流式请求总超时（10–3600） |
| `stream_timeout_seconds` | 600 | 流式请求总超时（10–7200） |
| `log_retention_days` | 30 | 日志保留天数，每小时清理一次（1–3650） |
| `alert_enabled` | 1 | 余额告警邮件开关 |
| `alert_cooldown_seconds` | 3600 | 同一渠道告警最小间隔 |
| `smtp_host` / `smtp_port` | 空 / 587 | SMTP 服务器与端口 |
| `smtp_username` / `smtp_password` | 空 | SMTP 账号；密码留空表示不修改 |
| `smtp_from` / `smtp_to` | 空 | 发件人 / 收件人（多个用逗号分隔） |
| `smtp_tls` | 0 | `1` 用 SSL（465），`0` 用 STARTTLS（587） |

## 调用接口

鉴权：`Authorization: Bearer <接入密钥>`（也接受 `x-api-key`）。

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| POST | `/v1/chat/completions` | 对话，支持 `stream` |
| POST | `/v1/completions` | 文本补全 |
| POST | `/v1/embeddings` | 向量 |
| POST | `/v1/responses` | Responses API（JSON） |
| GET | `/v1/models` | 返回唯一的对外模型 ID |

请求体的 `model` 必须等于对外模型 ID，否则返回 404；网关转发时会把它替换成该渠道的上游模型。
其他 `/v1/*` JSON 接口按同一规则转发。目前**只接受 JSON 请求体**，multipart 上传（图片/音频/文件）返回 415。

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
| 调用返回 404 `model_not_found` | `model` 必须与「设置 → 对外模型 ID」完全一致 |
| 渠道一直“需手动恢复” | 设计如此：无余额 / Key 失效不自动重试；充值或换 Key 后点「恢复」 |
| 没收到余额告警邮件 | 检查 SMTP 配置并点「发送测试邮件」；只有余额类错误才发，且同渠道 1 小时一封 |
| 手动模式下报错不切换 | 手动模式就是固定渠道，不切换；需要容错请切回自动模式 |
| 主渠道一直不被重试 | 设计如此：要求网关静默满 15 分钟（避免切回后重建 prompt 缓存、多花钱）；持续有流量时会一直用备用渠道。多条同时降级时每次静默只放回优先级最高的一条，其余等下一次静默；需要立刻切回可在渠道页点「恢复」 |
| 打开就是登录页，没有初始化 | 已经初始化过；忘记密码可删除数据库 `settings` 表中的 `admin_password_hash` 后重启 |
| 调用返回 401 `invalid_api_key` | 接入密钥错误或被停用；到「设置 → 接入密钥」核对 |
| 调用返回 503 `no_channel` | 没有可用渠道，或全部是 `manual_down`；到「渠道」检查 |
| 上游 200 但客户端报错 | 上游返回了错误对象，网关按失败处理并切换；详情见日志的 `err` |
| 流式输出被“攒”到一起 | 反向代理开了缓冲；按上面的 nginx 配置关掉 `proxy_buffering` |
| Token 统计为 0 | 上游没有返回 `usage`；网关不估算 Token |

## 开发与测试

```bash
go build -o apihub .          # 构建
go vet ./... && go test ./... # 单元测试（错误分类、URL 拼接、CSV 转义、状态机）
python3 e2e/e2e.py            # 54 项端到端断言（故障转移、静默恢复、手动模式、邮件、排序保存）
cd e2e/ui && npm install && node ui_test.mjs   # 37 项界面渲染断言（jsdom）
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
