# 边缘代理与 HTTP 入口安全

Sub2API Plus 支持长时间运行的 SSE 和 WebSocket 请求。入口防护不应设置统一的响应 `WriteTimeout`，否则会提前终止正常的长文本生成和流式连接。

## 应用默认限制

- `server.max_header_bytes: 65536`：将 HTTP/1 请求头限制为 64 KiB，Go 会将其映射为对应的 HTTP/2 header-list 上限。
- `server.read_header_timeout: 10`：限制慢速请求头攻击，不限制请求处理时间和响应流持续时间。
- `server.max_request_body_size: 268435456`：全局 256 MiB 请求体安全上限。
- `gateway.max_body_size: 268435456`：供多模态、Gemini、图像、视频和批量图像端点使用的网关上限。
- `gateway.text_max_body_size: 33554432`：将已知纯文本端点 `/embeddings` 和 `/alpha/search` 限制为 32 MiB。
- H2C 默认每个连接最多 50 个并发流、2 MiB 连接上传窗口和 512 KiB 单流上传窗口。
- 无效凭据滥用防护按可信客户端 IP 统计，IPv6 按 `/64` 聚合：60 秒内允许 120 次失败，超限后封锁 60 秒。该限制按实例生效；多实例的统一防护仍应由负载均衡器、CDN 或 WAF 完成。
- `gateway.request_body_memory_budget_bytes` 是网关入口共享的请求体分配预算。未配置时取物理内存、cgroup 限额和 `GOMEMLIMIT` 中有效上限的最小值，再取四分之一，最低 1 GiB；显式值按原值使用，`0` 禁用此项预算。分段读取、合并、解压和 JSON 规范化中尚在使用的缓冲均计入预算；中间分配不再使用时释放额度，请求仍引用的最终正文一直计到处理函数返回。预算不足返回 503 和 `Retry-After`，单请求超限仍返回 413。这个预算不等同于进程总堆或 RSS 上限。
- 压缩请求解压后上限为 64 MiB，超限拒绝而不截断；Zstd 每请求限制为 8 MiB 窗口和一个解码工作线程。
- `gateway.request_body_read_timeout_seconds: 120` 限制一次停滞的正文读取；`gateway.downstream_write_timeout_seconds: 120` 限制一次写入或 flush。成功后清除对应截止时间，不限制 SSE 的总时长。
- `gateway.max_line_size: 524288000` 维持 500 MiB 单行兼容上限；`sse_event_max_bytes: 0` 表示事件沿用该上限，`sse_event_max_lines: 4096` 还限制缺少分隔符的短行流。`sse_queue_max_bytes: 8388608` 约束排队字节，超过 8 MiB 的单个合法帧仍可单独占用队列；消费者当前帧、生产端扫描和分配缓冲需要另留余量。
- 客户端断开后，上游流只会在有限窗口内继续等待晚到用量。常规流默认 180 秒，OpenAI 图像链默认 900 秒，心跳不会延长窗口；超时后只结算已收到的用量。关闭空闲超时不会取消断线后等待的安全上限。

不要增加覆盖整个应用的单一请求信号量。一个合法 SSE 请求可能持续数十分钟，长期占用该信号量。连接数和未认证请求应在边缘控制；已认证用户和 API Key 的并发仍由应用负责。

## 请求体预算与容量核对

同时计算活跃流继续持有的正文和正在上传、解码或规范化的中间缓冲。比如 200 条长流每条持有 4 MiB，即约 800 MiB；32 条 Zstd 并发再占 256 MiB 窗口预算，尚未计入输入输出。旧部署若把示例中的 1 GiB 复制成显式配置，要采用自动预算须删除该固定项。分别观察 503、帧超限、垃圾回收后保留堆、队列和数据库等待，并为各类缓存和 SSE 帧单独留出余量。

## 运行时监控

摘要会话、Responses 延续绑定与 Anthropic 摘要绑定各有 16,384 项及 32 MiB 计账存储上限（每项另计 512 字节管理开销）。任一上限命中都会淘汰最旧使用项，TTL 不保证仍能续接。通知可在拥塞或退出时丢弃并计数，不能把已提交计费记录按通知策略丢弃。平台配额刷新器关闭时，镜像更新在用量任务内使用独立五秒数据库期限，失败需核对日志，不能当成已重试。默认同步溢出策略下，提交请求可能等待该次数据库更新。旧 Read 参数仍逐步校验增长的 JSON 前缀，分配量下降不等同于校验 CPU 下降。

## 可信客户端 IP

Sub2API Plus 默认关闭 `security.trust_forwarded_ip_for_api_key_acl`，升级时也会保留已有选择。关闭时以 Gin 的 `server.trusted_proxies` 链为准；该列表只能填写直接连接 Sub2API Plus 的代理 IP/CIDR，通常是本机 Nginx/Caddy 地址或私有负载均衡子网，显式留空表示不信任任何转发 IP。

开启原始转发头接管后，日志和安全敏感链路会按顺序检查 `security.forwarded_client_ip_headers` 中的自定义请求头，再回退到 `CF-Connecting-IP`、`X-Real-IP` 和 `X-Forwarded-For`。请求头名称不区分大小写，加载时会规范化、去重，并限制为最多 16 个合法 HTTP 字段名；值必须包含 IP 字面量，可使用逗号分隔，非法值会被跳过，并优先选择公网地址。

自定义请求头可通过 YAML 或逗号分隔的 `SECURITY_FORWARDED_CLIENT_IP_HEADERS` 环境变量配置；显式空环境变量会清除 YAML 值。管理后台也可以实时修改，保存后无需重启。每个请求会同时快照开关和请求头列表，避免一次请求混用新旧设置；关闭接管开关后，自定义请求头会被完全忽略。

新安装会在数据库初始化时保存自定义请求头列表，现有安装缺少数据库值时会从 YAML 回填。隐藏的迁移标记可防止后续管理员选择被覆盖。设置读取失败或持久化列表格式错误时，系统会安全回退到可信代理模式并清空自定义请求头；迁移写入失败时，本次进程继续使用已计算的安全模式并记录警告。

原始转发头接管不会验证直接对端，因此所有内置和自定义请求头都可能被直连客户端伪造。仅当防火墙已限制源站只能由 CDN 或负载均衡器访问时才可开启，并要求边缘代理覆盖这些请求头，而不是在客户端值后追加内容。

同机代理示例：

```yaml
server:
  trusted_proxies:
    - 127.0.0.1/32
    - ::1/128
```

## Nginx 基线

在 `http` 块中定义共享限流区。以下数值只是偏保守的起点，应按真实合法流量调整，不能直接视为所有环境的容量目标。

```nginx
limit_conn_zone $binary_remote_addr zone=sub2api_conn:20m;
limit_req_zone  $binary_remote_addr zone=sub2api_auth:20m rate=5r/s;
limit_req_zone  $binary_remote_addr zone=sub2api_api:40m rate=30r/s;
map $http_upgrade $connection_upgrade {
    default upgrade;
    ''      close;
}

server {
    listen 443 ssl http2;
    server_name api.example.com;

    client_header_timeout 10s;
    client_body_timeout 150s;
    client_max_body_size 256m;
    large_client_header_buffers 4 16k;
    limit_conn sub2api_conn 40;

    # 登录、注册、2FA、验证码和 OAuth 等真实认证路由。
    location ^~ /api/v1/auth/ {
        limit_req zone=sub2api_auth burst=10 nodelay;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $remote_addr;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_pass http://127.0.0.1:8080;
    }

    location ~ ^/(v1/)?(embeddings|alpha/search)$ {
        client_max_body_size 32m;
        limit_req zone=sub2api_api burst=60 nodelay;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $remote_addr;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_pass http://127.0.0.1:8080;
    }

    location / {
        limit_req zone=sub2api_api burst=60 nodelay;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $remote_addr;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection $connection_upgrade;
        proxy_buffering off;
        proxy_request_buffering off;
        proxy_read_timeout 1800s;
        proxy_send_timeout 1800s;
        proxy_pass http://127.0.0.1:8080;
    }
}
```

`client_body_timeout` 限制两次客户端正文读取之间的停顿，不限制上传总时长。反向代理可将其设得比 `gateway.request_body_read_timeout_seconds`（默认 120 秒）长，这样应用先超时并能返回结构化 408；若代理先超时，客户端可能只收到边缘错误。

如果在 `http` 块启用了 Nginx gzip，必须从 `gzip_types` 排除
`text/event-stream`，且不能为 Sub2API 使用 `gzip_types *`。上面的
`proxy_buffering off` 只关闭代理缓冲，不会关闭 gzip 响应过滤器。普通响应应使用
明确的类型列表：

```nginx
gzip on;
gzip_types text/plain text/css application/json application/javascript application/xml image/svg+xml;
```

如果共享全局配置无法按内容类型排除 SSE，应在流式 API 路由对应的 location 中设置
`gzip off;`，Web UI 和静态资源仍可继续使用 gzip。

除非 Nginx 的 real-IP 处理已严格限制为明确的可信代理 CIDR，否则不要使用请求传入的 `$http_x_forwarded_for`。

## Caddy 与 CDN

仓库内置的 `deploy/Caddyfile` 设置了 64 KiB 请求头上限、10 秒请求头超时和 256 MiB 请求体上限，并用 TCP 对端地址覆盖转发地址，因此它是“客户端直连 Caddy”的基线。

Caddy 位于 CDN 后方时，不能原样使用 `{remote_host}` 转发配置，否则所有用户都会被归属到 CDN 出口地址，入口拒绝聚合和无效鉴权限流也会把无关用户合并统计。

内置 Caddy 配置不设置 `flush_interval`，让 Caddy 自动刷新 `text/event-stream`
响应并把客户端取消继续传递至上游。不要全局设置该项：正值会增加流式延迟，Caddy
2.6.2 的特殊值 `-1` 还会导致客户端断开后反向代理请求继续运行。压缩配置必须使用
明确的响应类型列表，不能改成 `text/*` 或简写的 `encode gzip zstd`，因为两者都会
匹配 `text/event-stream` 并可能把 SSE 缓冲至响应结束。流式响应应保持不压缩，Web
UI、JSON 和静态资源仍可压缩。

CDN 部署应先用防火墙限制源站只接受当前 CDN 出口 CIDR，再将这些准确范围配置为 Caddy 可信代理，并从 Caddy 解析后的 `{client_ip}` 生成上游请求头：

```caddyfile
{
	servers {
		trusted_proxies static 192.0.2.0/24 2001:db8:1234::/48
		trusted_proxies_strict
		client_ip_headers CF-Connecting-IP X-Forwarded-For
	}
}

api.example.com {
	reverse_proxy 127.0.0.1:8080 {
		header_up X-Real-IP {client_ip}
		header_up X-Forwarded-For {client_ip}
	}
}
```

示例中的文档网段必须替换为 CDN 官方发布并持续维护的出口网段。只有在源站直连已被阻断、且 Caddy 仅信任这些 TCP 对端时，`CF-Connecting-IP` 才可安全使用。Sub2API Plus 的 `server.trusted_proxies` 还需填写 Caddy 地址或其私有子网，使应用只接受 Caddy 重写后的头。

Caddy 核心不提供通用请求速率限制；应使用可信 CDN/WAF、受支持的限流模块或主机防火墙。

CDN/WAF 应在流量到达源站前执行连接数、请求头/请求体、机器人挑战以及按 IP/ASN 的速率限制。源站入口只允许 CDN 出口 CIDR 或私有负载均衡器，应用端口不能直接暴露到公网。

## DDoS 能力边界

应用层检查只能减少连接进入 Go 服务后的放大效应，无法吸收流量型攻击、TLS 洪泛、带宽耗尽或大规模分布式来源攻击。这些风险需要上游网络容量、CDN/WAF、云厂商防火墙和源站隔离共同处理。拒绝风暴期间还应避免高基数指标或逐请求写入数据库的安全日志。
