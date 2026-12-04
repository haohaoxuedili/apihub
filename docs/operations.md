# 运维手册

## 1. 部署形态

```
                    ┌──────────────┐
Internet ──HTTPS──► │ Nginx / Caddy │ ──HTTP──► apihub:8080 ──► 上游渠道
                    └──────────────┘                │
                                                    └── data/apihub.db
```

- apihub 只监听内网/回环地址，由反向代理终止 TLS；
- 单进程写入 SQLite，不需要 Redis、MySQL；
- 一个实例即可支撑日常团队/小规模对外服务；横向扩展需要把 SQLite 换成共享存储（当前不支持多实例共享库）。

## 2. 反向代理要点

流式（SSE）必须关闭缓冲，否则客户端会看到“一次性输出”：

```nginx
proxy_http_version 1.1;
proxy_set_header Connection "";
proxy_buffering off;
proxy_cache off;
proxy_read_timeout 600s;
proxy_send_timeout 600s;
```

Caddy：

```
gateway.example.com {
    reverse_proxy 127.0.0.1:8080 {
        flush_interval -1
    }
}
```

同时把请求体上限调到与网关一致（64 MB）：

```nginx
client_max_body_size 64m;
```

## 3. systemd 部署

```ini
[Unit]
Description=apihub API gateway
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=apihub
Group=apihub
ExecStart=/opt/apihub/apihub -addr 127.0.0.1:8080 -data /opt/apihub/data
WorkingDirectory=/opt/apihub
Restart=always
RestartSec=3
LimitNOFILE=65535
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=true
ReadWritePaths=/opt/apihub/data

[Install]
WantedBy=multi-user.target
```

```bash
useradd -r -s /usr/sbin/nologin apihub
install -d -o apihub -g apihub /opt/apihub/data
systemctl daemon-reload && systemctl enable --now apihub
```

## 4. Docker

```bash
docker compose up -d --build
docker compose logs -f --tail=100
```

- 容器内 `DATA_DIR=/data`，映射到宿主 `./data`；
- 容器以 UID 10001 运行，挂载目录需要可写：`chown -R 10001:10001 ./data`；
- 升级：`docker compose pull && docker compose up -d`（自建镜像则重新 `build`）。

## 5. 备份与恢复

数据库是单文件 + WAL，**不要直接复制运行中的 `.db`**（可能缺少 WAL 中的事务）。

在线备份：

```bash
sqlite3 /opt/apihub/data/apihub.db ".backup '/backup/apihub-$(date +%F).db'"
```

离线备份：

```bash
systemctl stop apihub
tar czf /backup/apihub-$(date +%F).tar.gz -C /opt/apihub data
systemctl start apihub
```

恢复：

```bash
systemctl stop apihub
rm -f /opt/apihub/data/apihub.db*
cp /backup/apihub-2026-12-03.db /opt/apihub/data/apihub.db
chown apihub:apihub /opt/apihub/data/apihub.db
systemctl start apihub
```

建议每天备份并保留 7–30 天；备份文件含渠道 Key 与管理员密码哈希，请加密存放。

## 6. 升级

1. 备份数据库；
2. 替换二进制（或镜像）；
3. 重启。启动时自动执行 `CREATE TABLE/INDEX IF NOT EXISTS`，可重复执行；
4. 打开控制台确认渠道与统计正常。

回滚：换回旧二进制 + 恢复备份。数据库结构只增不减，旧版本可读新库（新增列除外时需回滚备份）。

## 7. 监控

| 项 | 方式 |
| --- | --- |
| 存活 | `GET /healthz`，200 且 `{"ok":true}` |
| 成功率 | 概览页「成功率」，或 `GET /api/overview?range=1h` 的 `totals` |
| 渠道异常 | 概览页失败原因 Top；`logs?status=fail&range=1h` |
| 余额告警 | 配置 SMTP 后可收邮件；同渠道 1 小时最多一封 |
| 延迟 | `avg_latency_ms`、渠道详情趋势图 |
| 资源 | 进程 RSS 通常 < 100 MB；SQLite 文件随日志增长 |

简单探活脚本：

```bash
curl -fsS http://127.0.0.1:8080/healthz || systemctl restart apihub
```

## 8. 性能与容量

- 日志是主要增长源：每条尝试一行，约 300–500 字节；10 万请求/天约 30–50 MB/天。
- `log_retention_days` 默认 30 天，每小时清理一次；清理后空间复用，但文件不缩小，必要时 `VACUUM`。
- 筛选已对 `ts`、`channel_id`、`req_model`、`api_key_name` 建索引。
- 单条 SQLite 写入是串行的；如果日志量非常大（> 50 req/s 持续），考虑把 `log_retention_days` 调小或改为外部日志库（需要二次开发）。
- 网关本身无状态（除 SQLite），CPU 消耗主要在 JSON 解析与 SSE 转发。

## 9. 安全清单

- [ ] 已完成初始化，管理员密码足够强
- [ ] 控制台只在 HTTPS 后暴露，或仅内网访问
- [ ] `data/` 权限 700，属主为运行用户
- [ ] 备份加密，且不放在 Web 目录（含渠道 Key 与 SMTP 密码）
- [ ] 定期轮换接入密钥（设置页可停用旧密钥）
- [ ] 渠道 Key 使用最小权限/限额的上游账号

## 10. 故障排查

| 现象 | 排查 |
| --- | --- |
| 启动失败 `open database` | `data/` 不存在或不可写；检查属主与磁盘空间 |
| 502 且日志 `upstream unreachable` | 渠道 Base URL 错误、DNS、出网被拦；用「测试」按钮验证 |
| 全部渠道 429 | 上游限流；降低并发或增加渠道，网关只做切换不做限速 |
| 渠道反复 `auto_down` ↔ `active` | 上游不稳定；调大 `fail_threshold`/`recover_idle_seconds`，或停用该渠道 |
| 统计与实际请求数不一致 | 概览只统计最终请求；对比日志时勾选「只看最终请求」 |
| 日志页很慢 | 缩小时间范围；检查 `log_retention_days` 与数据库大小 |
| 修改设置不生效 | 设置写入数据库并立即生效；超时类参数对下一个请求生效 |
| 忘记管理员密码 | 停服 → `sqlite3 data/apihub.db "DELETE FROM settings WHERE key='admin_password_hash';"` → 启动后重新初始化 |

## 11. 迁移

迁移到新机器：

```bash
systemctl stop apihub
rsync -a /opt/apihub/data/ new-host:/opt/apihub/data/
# 新机器放好二进制与 systemd unit 后启动
```

接入密钥、渠道、设置、日志全部在 `data/apihub.db` 中，无需额外导出。
