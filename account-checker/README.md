# Sub2API 账号降智检测与自动调度插件 (`sub2api-account-checker`)

为 **Sub2API (`v0.2.26+`)** 打造的独立伴生账号管理插件，支持通过 Sub2API 管理员侧边栏（`custom_menu_items`）同源无缝嵌入，也可独立新窗口访问。

## 核心能力

1. **定时错峰探测（20–30 分钟随机抖动）**：
   - 每个账号独立随机间隔探测，支持最大并发数控制，避免同时并发触发上游风控。
   - 通过 Sub2API Admin API 自动获取账号凭据与绑定代理（支持 HTTP/HTTPS/SOCKS5 及鉴权），直连上游协议发送自定义探测题目（含 OpenAI OAuth Codex Responses、OpenAI API Key、Anthropic、Gemini/Antigravity），并在 Token 临期或 401 时自动调用 Sub2API 刷新 OAuth Token。
2. **内置降智题库与自定义扩展（最多 8 题，拖拽排序）**：
   - **题目一 `Ciallo 暗号`**：发送 `ciallo`，识别正常颜文字暗号（如 `Ciallo~(c・w<)★` / `Ciallo～(∠・ω< )⌒★`）vs 降智回复（`Ciallo!`）。
   - **题目二 `糖果推理`**：纯逻辑摸糖题，智能提取最终答案（支持 `\boxed{}`、结论句、加粗结论与末句兜底），仅 `21` 判正常，其余均判降智。
   - 每道题可独立切换 **`判定降智` / `仅观察` / `禁用`**，支持自定义新增关键词包含/排除、正则匹配与精确数字题。
3. **降智自动停单 + 归类隔离 5 天 + 满 5 天自动复测恢复**：
   - 触发降智时自动关闭调度（`schedulable=false` 停止接单）、保存原有分组与备注、自动归类移入 `降智隔离` 分组（不存在则按平台自动创建）、写入降智原因与预计复测时间备注，并持久化锁定 **5 天** 冷静期（容器重启不丢计时）。
   - 满 5 天后在**不对外恢复接单**的前提下自动定向直连复测：
     - 复测通过 → 自动还原原分组、清理/更新备注、重新开启 `schedulable=true` 恢复接单；
     - 复测仍降智 → 按策略自动顺延 5 天循环复测，或转入“待人工处理”状态并发送 Telegram / Webhook 告警；
     - 复测遇临时 503/429/超时 → 仅顺延短重试间隔（默认 30 分钟），绝不误判恢复或粗暴再罚 5 天。
4. **被动降智检测 + 高用量跳过探测 + 隔离期保活养号**：
   - **Codex 被动降智检测（零额外 Token）**：从主动探测、隔离期保活及 `sub2api` 网关实时推送（`POST /api/passive-signals/codex`，支持 `X-Passive-Token`）的 OpenAI OAuth 2xx 响应中，基于 `x-codex-safety-buffering-enabled` 响应头与未显式传 `top_p` 时的 `top_p=0.98` 双信号交叉校验（严格规避 `*-sol` / `top_p=1.0` / `*-luna` 误判），支持仅观察、自动触发复测与直接隔离。
   - **高用量跳过主动探测与保活**：在 5h/7d 软上限保护基础上提供独立高用量跳过底线（支持自定义 50–100% 及无 `reset_at` 新鲜快照兜底），可选冷却复测高用量短顺延（绝不延长 5 天冷却期）。
   - **隔离期保活养号（默认关闭，按需开启）**：在 5 天隔离期间保持 `schedulable=false` 不接业务单，按活跃时段、时区、抖动间隔与每日上限，通过绑定代理与 `codex-tls-bridge` 发送低频多轮日常对话（会话持久化于 SQLite），并顺带采集被动恢复信号；遇高用量/限流自动跳过，临时异常绝不顺延冷却期。
   - Go 网关对接环境变量（参见根目录 `docker-compose.rust-gateway.yml`）：`GATEWAY_OPENAI_CODEX_PASSIVE_SIGNAL_ENABLED=true`、`GATEWAY_OPENAI_CODEX_PASSIVE_SIGNAL_ENDPOINT_URL=http://sub2api-checker:8090/api/passive-signals/codex`、`GATEWAY_OPENAI_CODEX_PASSIVE_SIGNAL_TOKEN=<token>`。
   - **Rust TLS Bridge 透传与指纹对齐**：生产环境务必在 `.env` 配置 `CODEX_TLS_BRIDGE_URL=http://codex-tls-bridge:8090` 与 `CODEX_TLS_BRIDGE_AUTH=<secret>`（由 `docker-compose.yml` 显式透传），使探测与保活复用与 Go 网关一致的 `X-Bridge-Account-Id: sub2api-<id>`、精确 `X-Bridge-Header-Order`、`Content-Encoding: zstd`、`codex_cli_rs` 版本与官方 Codex `instructions`，避免回退 `curl_cffi(chrome)` 造成 TLS/UA 错配。
   - **`quota_guard` 与 Go 网关 Milestone 1/3 软排水协同**：Go 网关在 2xx 首包响应头实时落库 `codex_5h_used_percent` / `codex_7d_used_percent` 水位快照并执行选号软排水；`account-checker` 仅在达到更高保护阈值（如 85%/92%）时通过 `POST /schedulable` 停单、在 95%+ 时跳过探测/保活，且修改备注/分组/代理时绝不回传旧 `extra`，二者分层互补、互不覆盖水位。
5. **可视化管理面板**：
   - 顶部连接/同步状态、多维筛选与排序、策略覆盖概览与可用并发统计；
   - 每账号 `5h / 7d` 额度进度条、状态演变时间轴（`降智 X 天 → 正常 Y 小时`）、每题最近 20 次彩色短柱 sparkline（悬停看详情、点击看完整原始回答历史）；
   - 12 标签页「检测设置」弹窗、`503 统计` 趋势分析、`插件日志` 实时审计抽屉与手动提前解封/强制隔离/立即保活控制。

## 本地开发与测试

### 后端
```bash
cd backend
python -m venv .venv
.\.venv\Scripts\pip install -r requirements.txt
.\.venv\Scripts\pytest -v
```

### 前端
```bash
cd frontend
npm install
npx vue-tsc --noEmit
npm run build
```

## 生产部署架构（VPS `/opt/sub2api-checker`）

- 独立伴生 Docker Compose 栈，加入 Sub2API 容器所在外部 Docker 网络（`sub2api-network`），不修改 `/opt/sub2api-docker/docker-compose.yml`。
- 仅监听宿主机回环 `127.0.0.1:65214`，由宿主机 Caddy 在 `https://sub2api.example.com/ext/account-checker/` 同源反代。
- 数据持久化于 `/opt/sub2api-checker/data/checker.db`（SQLite WAL 模式）。
- 通过 Sub2API `custom_menu_items`（`visibility: "admin"`）挂载至管理后台侧边栏「账号检测」，并经 `GET /api/v1/auth/me` 验证管理员 JWT。
