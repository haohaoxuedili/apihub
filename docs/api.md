# 接口文档

所有接口返回 JSON（日志导出除外）。时间字段均为 **Unix 秒**（UTC 时间戳），前端按浏览器时区展示。

## 1. 转发接口（客户端用）

### 鉴权

```http
Authorization: Bearer <接入密钥>
```

也接受 `x-api-key: <接入密钥>`。密钥在「设置 → 接入密钥」创建，可停用或删除。

### 端点

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| POST | `/v1/chat/completions` | 对话补全，`stream=true` 时 SSE |
| POST | `/v1/completions` | 文本补全 |
| POST | `/v1/embeddings` | 向量 |
| POST | `/v1/responses` | Responses API |
| GET | `/v1/models` | 唯一的对外模型 ID |

请求体的 `model` 必须等于「对外模型 ID」（`settings.public_model`）；转发时会被替换成该渠道的上游模型 ID。
`public_model` 为空时按渠道模型名路由（兼容旧数据）。

### 请求示例

```bash
curl https://gateway.example.com/v1/chat/completions \
  -H "Authorization: Bearer $API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gpt-4o-mini",
    "messages": [{"role": "user", "content": "你好"}],
    "stream": false
  }'
```

### 响应头

| 头 | 说明 |
| --- | --- |
| `X-Request-Id` | 请求追踪 ID，与日志 `request_id` 一致 |
| `X-Apihub-Channel` | 实际处理请求的渠道 ID（仅在成功响应上） |

### 错误

上游错误会原样透传（状态码 + JSON 错误体）。网关自身错误：

| 状态 | code | 场景 |
| --- | --- | --- |
| 400 | `invalid_request_error` | 缺少 `model`、请求体不是 JSON |
| 401 | `invalid_api_key` | 密钥缺失、错误或已停用 |
| 413 | `invalid_request_error` | 请求体超过 64 MB |
| 415 | `invalid_request_error` | 非 JSON 请求体（multipart） |
| 503 | `no_channel` | 该模型没有可用渠道 |

```json
{"error": {"message": "no available channel for model gpt-4o", "type": "apihub_error", "code": "no_channel"}}
```

## 2. 控制台接口（管理员用）

### 会话

除 `/api/login`、`/api/setup` 外均需登录 Cookie `apihub_session`，或用管理 Token（见下方「管理 API」）代替。
写操作（POST/PUT/DELETE）用 Cookie 时必须带：

```http
X-Apihub-CSRF: 1
Content-Type: application/json
```

跨域 Origin 会被拒绝。未登录返回 `401 {"error":"unauthorized"}`，未初始化返回
`428 {"error":"setup required"}`。

| 方法 | 路径 | 请求体 | 说明 |
| --- | --- | --- | --- |
| POST | `/api/setup` | `{password, site_name?}` | 仅首次可用；返回 `{ok, api_key}` |
| POST | `/api/login` | `{password}` | 成功写入会话 Cookie |
| POST | `/api/logout` | — | 清除会话 |
| GET | `/api/me` | — | `{authenticated, initialized, site_name, version}` |
| PUT | `/api/password` | `{old_password, new_password}` | 修改密码，轮换会话签名 |

登录失败按 IP 限速：10 分钟内最多 12 次。

### 概览

```http
GET /api/overview?range=24h
```

`range`：`1h` `6h` `24h`（默认）`7d` `30d`；也可以直接传 `from`/`to`（Unix 秒）按日期区间查询，
此时 `range.label` 返回 `custom`。

```json
{
  "range": {"label": "24h", "from": 1796227200, "to": 1796313600, "step": 1800},
  "totals": {
    "requests": 1280, "success": 1264, "failed": 16, "failovers": 42,
    "prompt_tokens": 1200000, "completion_tokens": 340000, "total_tokens": 1540000,
    "avg_latency_ms": 820, "active_channels": 4, "down_channels": 1
  },
  "series": [{"ts": 1796227200, "requests": 12, "success": 12, "tokens": 4300}],
  "channels": [{"id": 1, "name": "主渠道", "model": "gpt-4o-mini", "priority": 10,
                "status": "active", "attempts": 900, "successes": 890,
                "total_tokens": 1200000, "avg_latency_ms": 760}],
  "errors": [{"status_code": 429, "error": "Rate limit reached", "count": 9}],
  "recent": [],
  "mode": "auto",
  "public_model": "gpt-4o-mini",
  "manual_channel_id": 0,
  "concurrency": 3,
  "live": {"rpm": 12, "tpm": 4300}
}
```

`concurrency` 是正在处理、尚未返回的调用数；`live` 是最近 60 秒的请求数与 Token 数。

### 渠道

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/api/channels` | 全部渠道 + 全生命周期统计；`api_key` 已脱敏 |
| POST | `/api/channels` | 新建 |
| GET | `/api/channels/{id}?range=24h` | 详情：配置（含明文 Key）、区间统计、趋势、最近 20 条日志 |
| PUT | `/api/channels/{id}` | 更新；`api_key` 传空字符串表示不修改 |
| DELETE | `/api/channels/{id}` | 删除（历史日志保留） |
| POST | `/api/channels/apply` | 一次性保存排序与删除：`{"order":[3,1,2],"deleted":[4]}` |
| POST | `/api/channels/{id}/test` | 真实调用测试：向 `{base_url}/v1/chat/completions` 发 `max_tokens=1` 的请求，25s 超时，返回 `ok`、`latency_ms`、`tokens`、`model` |
| POST | `/api/channels/{id}/move` | 上移/下移渠道：`{"direction":"up"｜"down"}` |
| POST | `/api/channels/{id}/recover` | 恢复为 `active`，连续失败清零 |
| POST | `/api/channels/{id}/disable` | 手动停用为 `manual_down` |

新建只填三个字段（名称可选，留空时用 URL 域名）：

```json
{
  "base_url": "https://api.example.com/v1",
  "api_key": "sk-upstream",
  "model": "deepseek-chat"
}
```

字段约束：

- `base_url` 必须以 `http://` 或 `https://` 开头，结尾 `/` 会被去掉；
- `model` 是**供应商的上游模型 ID**，网关转发时用它替换客户端请求里的模型名；
- 仍然接受旧字段 `upstream_model`，与 `model` 同时存在时以 `upstream_model` 为准；
- `priority` 省略或为 0 时自动排到**最后**（`MAX(priority)+1`）；
- 更新时 `priority`/`weight` 传 0 表示保持原值；`api_key` 传空表示不修改；
- `POST /api/channels/apply` 在一个事务里删除渠道并把剩余渠道重排为 1..N，用于 WebUI 的「保存更改」。

渠道状态：`active`（正常）、`auto_down`（连续失败自动降级，静默期后按优先级放回一条重试）、
`manual_down`（需人工恢复）。

### 日志

```http
GET /api/logs?channel_id=1&range=24h&status=fail&final=1&page=1&page_size=50
```

| 参数 | 说明 |
| --- | --- |
| `channel_id` | 渠道 ID |
| `from` / `to` | Unix 秒，优先于 `range` |
| `range` | `1h` `6h` `24h` `7d` `30d` |
| `status` | `ok` / `fail` |
| `model` | 客户端模型名 |
| `key` | 接入密钥备注名 |
| `final` | `1` 只看最终结果（隐藏被切换的尝试） |
| `request_id` | 精确匹配 |
| `page` / `page_size` | 默认 1 / 50，最大 500 |

```json
{
  "logs": [{
    "id": 991, "ts": 1796310000, "request_id": "a1b2c3d4e5f60718",
    "attempt": 1, "final": false, "channel_id": 2, "channel_name": "备用渠道",
    "req_model": "gpt-4o-mini", "channel_model": "gpt-4o-mini",
    "path": "/v1/chat/completions", "stream": true, "ok": false, "status_code": 429,
    "err": "Rate limit reached", "prompt_tokens": 0, "completion_tokens": 0,
    "total_tokens": 0, "latency_ms": 120, "first_byte_ms": 0,
    "client_ip": "10.0.0.5", "api_key_name": "默认密钥"
  }],
  "total": 1, "page": 1, "page_size": 50
}
```

导出：`GET /api/logs.csv`，参数同上（忽略分页），最多 20000 行，UTF-8 BOM。

### 设置与密钥

| 方法 | 路径 | 请求体 / 说明 |
| --- | --- | --- |
| GET | `/api/settings` | 当前配置 |
| PUT | `/api/settings` | 见下方字段，全部可选（只更新传入的键） |
| POST | `/api/settings/test-mail` | 用已保存的 SMTP 配置发一封测试邮件 |
| GET | `/api/keys` | 密钥列表（含明文，仅管理员） |
| POST | `/api/keys` | `{name}` → 新密钥 |
| DELETE | `/api/keys/{id}` | 删除 |
| POST | `/api/keys/{id}/toggle` | `{enabled: true/false}` |
| GET | `/api/admin-tokens` | 管理 Token 列表（含明文，仅管理员） |
| POST | `/api/admin-tokens` | `{name}` → `{id,name,token,enabled,created_at}` |
| DELETE | `/api/admin-tokens/{id}` | 删除 |
| POST | `/api/admin-tokens/{id}/toggle` | `{enabled: true/false}` |

### 管理 API（用 Token 免登录调用）

除 `/api/login`、`/api/setup` 外的全部 `/api/*` 接口，都可以用管理 Token 代替浏览器会话调用，权限等同管理员。
管理 Token 在「设置 → 管理 API」生成（`sk-admin-…`，只在生成时显示一次，可停用/删除）。

```http
GET /api/channels
Authorization: Bearer sk-admin-xxxxxxxx
```

也接受请求头 `X-Apihub-Token: sk-admin-…`。用 Token 认证时**不需要** Cookie、`X-Apihub-CSRF` 头，也不做同源检查；
写操作仍要求 `Content-Type: application/json`。无 Token 且无会话返回 `401`；Token 无效或已停用同样返回 `401`。

因为 Token 权限很高，仅应在受信任的脚本 / 服务器上使用，切勿放入前端页面或公开仓库。通过 API 还可以把渠道切到手动模式、
恢复/停用渠道、重排优先级、改上游 Key、增删接入密钥、修改任意设置、导出日志等，例如：

```bash
# 把渠道 3 设为手动模式固定使用
curl -X PUT https://gateway.example.com/api/settings \
  -H "Authorization: Bearer sk-admin-xxx" -H "Content-Type: application/json" \
  -d '{"mode":"manual","manual_channel_id":3}'

# 恢复一个被降级的渠道
curl -X POST https://gateway.example.com/api/channels/2/recover \
  -H "Authorization: Bearer sk-admin-xxx" -H "Content-Type: application/json" -d '{}'
```

```json
{
  "site_name": "API 聚合台",
  "public_model": "gpt-4o-mini",
  "mode": "auto",
  "manual_channel_id": 0,
  "fail_threshold": 2,
  "recover_idle_seconds": 900,
  "max_attempts": 5,
  "request_timeout_seconds": 300,
  "stream_timeout_seconds": 600,
  "log_retention_days": 30,
  "alert_enabled": true,
  "alert_cooldown_seconds": 3600,
  "smtp_host": "smtp.example.com",
  "smtp_port": 587,
  "smtp_username": "alert@example.com",
  "smtp_password": "",
  "smtp_from": "alert@example.com",
  "smtp_to": "me@example.com",
  "smtp_tls": false
}
```

`mode` 只能是 `auto` 或 `manual`；`manual_channel_id` 为 0 表示未选择。
`recover_idle_seconds` 即「静默重试间隔」，默认 900 秒（15 分钟）；每次静默只把优先级最高的一条
`auto_down` 渠道放回候选，由下一条请求充当探针，失败达到阈值后再降级，等下一次静默试下一条。
`smtp_password` 传空字符串表示保留原密码；GET 只返回 `smtp_password_set: true/false`。
数值会被限制在允许范围内，传 0 或负数使用默认值。

### 其他

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/api/meta` | 日志筛选项：`models`、`channels`、`keys` |
| GET | `/healthz` | 健康检查，含数据库 ping |

## 3. 状态码约定

| 状态 | 含义 |
| --- | --- |
| 200 | 成功 |
| 400 | 参数错误 |
| 401 | 未登录 / 密钥无效 |
| 403 | CSRF 头缺失或 Origin 不符 |
| 404 | 资源不存在 |
| 428 | 尚未初始化（未设置管理员密码） |
| 429 | 登录过于频繁 |
| 500 | 服务端错误 |
| 502/503/504 | 上游或渠道不可用（转发路径） |
