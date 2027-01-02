# 上游文件钩子台账

本表列出 otok 对**上游文件**的全部改动。fork 自有文件（`otok_*`、`otok/` 目录）不在此列。

同步上游起冲突时，先以官方代码为准解决冲突，再按本表逐条把钩子补回去。

- 用 `git grep -n "otok" -- ':!docs' ':!*otok*'` 可以快速核对钩子是否都在。
- 基线：v0.2.35（`ec1dc6514`，即 tag 本身）。

## 后端

| 文件 | 位置 | 改动 | 目的 |
| --- | --- | --- | --- |
| `backend/internal/payment/provider/factory.go` | `CreateProvider` 的 switch | `case payment.TypeOtokUSDT: return NewOtokUSDT(...)` | 注册 USDT provider |
| `backend/internal/service/payment_order.go` | `CreateOrder`，`createOrderInTx` 调用之后 | `payAmountStr, payAmount = otokCreateOrderPayAmount(...)` | 让返回给前端的应付金额、审计日志使用 USDT 唯一金额 |
| 同上 | `createOrderInTx`，`b.Save(ctx)` 之后、设置 `recharge_code` 之前 | `if order, err = s.otokPrepareUSDTOrderInTx(...); err != nil { return nil, err }` | 在同一事务内完成 USDT 报价、唯一金额预留，并改写 `pay_amount` / `expires_at` / `provider_snapshot` |
| 同上 | `selectCreateOrderInstance` 的 `SelectInstance` 调用 | 第 2 个参数 `""` 改为 `otokForcedProviderKey(req.PaymentType)` | USDT 订单只能选中 `otok_usdt` 实例。上游把 `supported_types` 为空的实例视为支持所有类型，不加限制会把 USDT 订单分给支付宝等实例 |
| `backend/internal/service/payment_config_providers.go` | `CreateProviderInstance`，易支付校验之后 | `s.otokValidateProviderInstance(ctx, 0, ...)` | 校验 USDT 实例：类型必须是 otok 类型；勾选的网络必须填地址；同时只能启用一个。非 otok 实例不能声明 otok 类型 |
| 同上 | `UpdateProviderInstance`，易支付校验之后 | `s.otokValidateProviderInstance(ctx, id, ...)` | 同上 |
| `backend/internal/service/upstream_billing_probe.go` | `fetchBilling`，`response_too_large` 判断之后、`404/405 → unsupported` 判断之前 | 3 行：`if otok := s.otokNewAPIBillingFallback(...); otok.handled { return otok.reply, otok.err }` | 上游不是 sub2api 时改走 new-api 的 `/api/log/token`：识别成功返回合成的 `sub2api.key_billing` 响应（状态 200），交回上游解析流程；失败返回原因码（如 `newapi_no_usage_log`、`http_error`），由上游 `probeLoadedAccount` 落库；不是 new-api 时原样落到 unsupported。v0.2.25 上游把探测拆成 `fetchBilling`（取数）+ `probeLoadedAccount`（落库），钩子随之从后者移到前者。账号编辑页「同步上游分组」的预览（`PreviewGroup`）也走 `fetchBilling`，对 new-api 账号会多请求一次 `/api/log/token`，成功时返回空分组信息（与没有钩子时一致），失败时提示读取失败 |
| `backend/internal/handler/handler.go` | `Handlers` 结构体末尾 | `Otok *OtokHandlers` | 挂载 fork handler |
| `backend/internal/handler/wire.go` | `ProvideSystemHandler` | `admin.NewSystemHandler(newOtokUpdateGuard(updateService), lockService)` | 禁用在线更新和回滚 |
| 同上 | `ProvideHandlers` 参数末尾和返回值 | 新增 `otokHandlers *OtokHandlers` 参数与 `Otok: otokHandlers` 字段 | wire 注入 |
| `backend/internal/handler/gateway_handler.go` | `Messages`，Anthropic 分支 `for {` 主循环之前 | `defer otokStartClaudeKeepalive(c, reqStream)()` | Claude 请求等上游超过 45 秒后先回 200 并定期写心跳，防止 Cloudflare 约 120 秒断开：非流式写空白（断开后上游照扣费、用户拿不到结果），流式在拿到上游响应头之前写 SSE `event: ping`（否则客户端收到 524）。心跳不计入 `Size()` / `Written()`，失败切换等上游判断不变。v0.2.30 上游在同一函数里加了 `prepareNonStreamDisconnectDrain`（非流式断开后继续等上游并记账），两者互不影响：它不改 `c.Request.Context()` 的取消语义，心跳仍在客户端断开时停止；实现在 `handler/otok_claude_nonstream_keepalive.go`、`handler/otok_claude_stream_keepalive.go` |
| `backend/internal/handler/ops_error_logger.go` | `writeErrorEvent`（v0.2.33 新增）开头 | `writer = otokStopSSEKeepalive(writer)` | 上游靠 `writer.(*opsCaptureWriter)` 判断 `event: error` 是否已经发过；Claude 流式请求的 `c.Writer` 外面包着保活 writer，不拆开就认不出来，客户端会收到两个 error 事件。先停心跳再拆，避免心跳插进错误事件中间；实现在 `handler/otok_claude_stream_keepalive.go`。上游自带的 `TestGatewayMessages_UpstreamCutAfterContentSendsOneErrorEvent` 会校验 |
| `backend/internal/service/openai_gateway_forward.go` | `Forward` 的 HTTP 错误处理，`invalidEncryptedContentError :=` 的 `\|\|` 条件里 | 加一行 `otokIsInvalidEncryptedContextError(upstreamCode, upstreamMsg) \|\|` | 中转上游用 `encrypted_context_invalid` 或笼统的 `invalid_request` 报告加密上下文失效时，同样走上游的「剥掉密文、同号重试一次并记入失效列表」；实现在 `service/otok_encrypted_context.go` |
| `backend/internal/repository/channel_monitor_v2_repo.go` | `GetConfig` 扫描完成之后、`UpdateConfig` 序列化 `platforms` 之后 | 各加一行 `cfg.GroupIDs = otokLiveChannelMonitorV2GroupIDs(ctx, r.db, cfg.GroupIDs)` | 读写渠道监控 V2 配置时剔除已删除分组：上游删分组不清理 `group_ids`，设置面板又只列现存分组，残留的 id 取消不掉，已删除分组的卡片会一直留在渠道状态页（管理员视角）。勾选的分组全被删光时保留原值（空列表 = 全部分组）；实现在 `repository/otok_channel_monitor_v2.go` |
| `backend/internal/service/channel_monitor_v2_error_taxonomy.go` | `ClassifyChannelMonitorV2Error`，上游 `quota_or_balance` 判断之后、`account_pool_unavailable` 之前 | 3 行：`if otokChannelMonitorV2ClientQuota(text) { return "quota_or_balance" }` | 本站拦下的用户 / key 额度用完（429）归为 `quota_or_balance`，不再落到「429 → `rate_or_capacity`」被算进分组可用率。这个函数用于后台错误明细，与下一条的聚合 SQL 保持一致；实现在 `service/otok_channel_monitor_v2.go` |
| `backend/internal/repository/channel_monitor_v2_aggregation.go` | `channelMonitorV2ErrorAggregationSQL` 的 `classified` CASE，上游 `quota_or_balance` 一行之后 | 1 行：`` ` + otokChannelMonitorV2ClientQuotaCaseSQL + ` -- otok ``（在原始字符串里拼接，标记用 SQL 注释） | 同上，作用于每分钟聚合写入的 `channel_monitor_v2_error_metrics_1m`。必须在 `WHEN status_code = 429` 之前，单测 `TestOtokChannelMonitorV2ClientQuotaHookInAggregationSQL` 校验；实现在 `repository/otok_channel_monitor_v2.go` |
| `backend/internal/server/router.go` | `registerRoutes`，`RegisterPaymentRoutes` 之后 | `routes.RegisterOtokRoutes(...)` | 注册 fork 接口（USDT、联系我们、降智检测） |
| `backend/cmd/server/wire.go` | `wire.Build` | 加入 `service.OtokProviderSet`、`handler.OtokProviderSet` | wire 注入 |
| 同上 | `provideAppLifecycle` 参数末尾 | `otokUSDT *service.OtokUSDTService`、`otokQuality *service.OtokQualityService`（各 1 行） | 优雅停机。v0.2.31 上游把清理逻辑从 `provideCleanup` 搬到了 `provideAppLifecycle`（wire 实际注入的是它），钩子随之搬过来 |
| 同上 | `provideAppLifecycle` 的 `backgroundSteps` 末尾 | `{"OtokUSDTService", ...Stop()}`、`{"OtokQualityService", ...Stop()}` | 优雅停机。放在 `backgroundSteps`（旧 worker 一开始排空就停），不放 `requestSupportSteps`（等在途请求结束才停）：两者都是定时任务，热重载时新旧 worker 并存，旧的要立刻让出。USDT 监听另有单例 leader 锁兜底 |
| 同上 | `provideCleanup` 里调用 `provideAppLifecycle` 的实参末尾 | `nil, nil, // otok` | `provideCleanup` 现在只是给 `wire_gen_test.go` 用的兼容包装，签名保持上游原样，fork 服务传 nil，这样测试文件不用改 |
| `backend/cmd/server/wire_gen.go` | 生成文件 | `cd backend/cmd/server && ~/go/bin/wire` 重新生成 | 不要手改 |

经核验以下上游文件**无需修改**：`payment/types.go`、`load_balancer.go`、`payment_fulfillment.go`、`payment_order_lifecycle.go`、`payment_config_limits.go`、`payment_config_service.go`、`update_service.go`。fork 通过 `init()`（`otok_usdt_register.go`）向上游的以下几张表追加 `otok_usdt` 条目，它们是 map，上游改名或改结构时需要跟着调整：

- `validProviderKeys`
- `providerSensitiveConfigFields`
- `providerPendingOrderProtectedConfigFields`

### 断开计量与结算

下表路径相对于 `backend/internal/`。合并时按函数和调用位置复核，策略开关、并发控制、帧校验与测试放在同目录的 `otok_*.go`。启动默认只观察，放量方法见 [README](README.md#断开后的计量和续读)。

| 上游文件 | 恢复钩子的位置及用途 |
| --- | --- |
| `server/routes/gateway.go` | `RegisterGatewayRoutes` 包装原入口中间件，传入并发槽 TTL，按入口冻结策略。 |
| `handler/ops_error_logger.go`、`handler/gateway_helper.go` | `setOpsSelectedAccount` 登记本次用户和账号，`wrapReleaseOnDone` 仅对已取得的名额使用续读生命周期。 |
| `pkg/httputil/upstream_drain.go`、`repository/http_upstream.go`、`service/plugin_runtime.go` | `NewUpstreamAttemptContext` 在解析原预算后绑定尝试，`doUpstreamRequest` 登记实际出站类型与响应追踪摘要，插件 `roundTrip` 也安装取消计时。 |
| `handler/openai_gateway_handler.go` | `usageRecordContext`、`wrapUsageRecordTaskContext` 携带追踪、登记提交与放弃。`submitUsageRecordTask` 保护断开和部分计量任务。Responses、Messages 出错不标成功。ResponsesWebSocket 在尝试开始和每轮 AfterTurn 处理可计费中断、轮次 ID 和强制提交。 |
| `handler/openai_chat_completions.go`、`handler/openai_images.go` | 有结果又有错误时保留计量，调度器不登记为成功。 |
| `handler/gateway_handler.go` | `Messages` 的 Gemini 分支登记转发结果、提交可验证的部分用量。普通任务入口按需要改用强制提交。 |
| `service/gateway_usage_billing.go`、`service/openai_gateway_usage.go` | `applyUsageBilling` 在 Apply 返回后记录回执，`writeUsageLogBestEffort` 标记最终写失败。通用和 OpenAI 计价失败时补追踪。 |
| `service/openai_gateway_forward.go`、`service/openai_gateway_grok.go` | `Forward`、`forwardGrokResponses` 出错时保留最终有效快照，沿用正常结果构造，跳过成功绑定，交还原错误。 |
| `service/openai_gateway_passthrough.go`、`service/openai_gateway_response_handling.go` | 普通与透传各自的流式读取、非流式读取、SSE 聚合、首次写失败、错误返回和绑定分支。区分中断与明确失败，拒绝跨响应 ID 部分计量，限制错误体解析，跳过心跳。 |
| `service/openai_gateway_chat_completions.go`、`service/openai_gateway_messages.go` | 兼容转发层保留计价字段，聚合读错或缺终帧交回部分结果，流式终帧处理独立推理。两处聚合读错都先走上游的 `newOpenAICompatBufferedReadFailoverError`（v0.2.33 起 Messages 也走），判定换号的不结算。聚合函数 v0.2.33 改名为 `readOpenAICompatBufferedTerminalWithImages`，多返回一个 `imageCounter`。 |
| `service/openai_gateway_cc_pipeline.go`、`service/openai_gateway_chat_completions_raw.go` | `scanCCStream`、`streamRawChatCompletions` 监测零用量覆盖与含正文的进度帧。 |
| `service/openai_gateway_chat_completions_anthropic_native.go`、`service/openai_gateway_responses_anthropic_native.go`、`service/openai_gateway_messages_anthropic_native.go` | 原生 Anthropic 兼容聚合在读空闲中断时保留用量，Messages 非流式缺少专属策略时接入有界等待。 |
| `service/gateway_forward_as_chat_completions.go`、`service/gateway_forward_as_responses.go`、`service/gateway_upstream_response.go` | 两个 Claude 桥按客户端流式标记选时限，`handleStreamingResponse` 在 EOF 或读错时检查缺尾部分隔符的完整计量。 |
| `service/antigravity_gateway_retry.go`、`service/antigravity_gateway_upstream.go`、`service/gateway_bedrock.go` | 初发、SmartRetry、单账号重试、直接转发与 Bedrock 的真正推理请求绑定原始客户端取消信号。 |
| `service/antigravity_gateway_claude.go`、`service/antigravity_gateway_compat.go`、`service/antigravity_gateway_streaming.go` | `Forward`、`consumeAntigravityCompatResponse`、`streamGeminiSSEAsClaude` 中断时带回可用计量和原始错误。 |
| `service/gemini_messages_compat_service.go`、`service/gemini_chat_completions_compat_service.go`、`service/gemini_interactions_service.go` | Forward、ForwardNative 与兼容入口安装临时 writer、转发和还原。转发改用续读 context 时沿用调用方设置的传输 profile（v0.2.35 起上游给 Gemini 请求加了 HTTP/2 PING 保活）。流式读错、JSON 和 SSE 聚合、信号判定、图片数、Responses 终帧分别按可验证用量收尾。 |
| `handler/gemini_v1beta_handler.go`、`handler/gemini_interactions_handler.go` | `GeminiV1BetaModels` 和 `GeminiV1BetaInteractions` 的最终非重试错误上交有效计量。 |
| `handler/gateway_web_search.go`、`service/openai_alpha_search.go`、`service/gateway_systemone.go`、`service/gateway_service.go` | 记录独立搜索选中的账号。两个 Alpha Search 请求构造器、`ForwardSystemOne`、`DoGrokNativeResponsesJSON` 仅解绑已准入的上游请求。 |
| `service/openai_ws_forwarder_ingress.go`、`service/openai_ws_http_bridge.go` | 原生 WS 轮次和 HTTP 桥的读写边界分别安装单轮时限、响应 ID、错误分类及部分快照，保留外部控制取消。 |
| `service/openai_ws_v2/passthrough_relay.go`、`service/openai_ws_v2_passthrough_adapter.go` | RelayOptions、RelayResult 和 relayState 交接本轮状态。Relay 及上下游读写循环跟踪轮次、退出和等待。适配器将未完成轮次交回 AfterTurn。 |
| `handler/grok_media.go`、`handler/seedance.go` | 创建结果不明时停止重放，短时独立处理绑定、待计费、领取。下载失败验证完成证据。创建时冻结分时计价策略，状态查询和后台任务共用领取逻辑。 |
| `service/grok_media.go`、`service/seedance.go`、`service/openai_gateway_service.go` | 待计费缓存加可选创建时刻标记，下载失败保留已核实结果，Seedance 创建与查询用限时策略，OpenAIForwardResult 携带任务定价时刻。 |

## CI

| 文件 | 位置 | 改动 | 目的 |
| --- | --- | --- | --- |
| `.github/workflows/backend-ci.yml` | `on:` | `push` + `pull_request` 改为 `push: tags: ['otok-v*']` + `workflow_dispatch` | 只在打 tag 或手动时跑，推送 `otok` 分支不触发 |
| `.github/workflows/security-scan.yml` | `on:` | `push` + `pull_request` + 每周 `schedule` 改为 `push: tags: ['otok-v*']` + `workflow_dispatch` | 同上 |
| `.github/workflows/backend-ci.yml` | `jobs.shell` | 加一行 `if: github.repository != 'zhoushun98/sub2api'` | fork 里跳过 `shell` job。它只测上游的 Apple container 部署脚本（`deploy/apple-container.sh`，2026-07 上游新增）和 compose 部署脚本，fork 用不到；跑在 `macos-15` 上，常因分不到运行机排队 15 分钟后被取消。2026-11-23 站长决定以后都不跑 |

## 前端

`frontend/pnpm-lock.yaml` 从 v0.2.33 起和上游一致。`0.2.32-otok.4` 曾单独把 axios、es-toolkit 锁到修复版本，上游 v0.2.33 已更新到更高版本，这处改动撤掉。

| 文件 | 位置 | 改动 | 目的 |
| --- | --- | --- | --- |
| `frontend/src/components/payment/providerConfig.ts` | 文件头 import | `import { OTOK_PROVIDER_CONFIG_FIELDS, OTOK_PROVIDER_SUPPORTED_TYPES } from '@/otok/payment'` | — |
| 同上 | `PROVIDER_SUPPORTED_TYPES` 末尾 | `...OTOK_PROVIDER_SUPPORTED_TYPES` | 后台服务商对话框可选 USDT 网络 |
| 同上 | `PROVIDER_CONFIG_FIELDS` 末尾 | `...OTOK_PROVIDER_CONFIG_FIELDS` | USDT 配置字段 |
| `frontend/src/components/payment/PaymentMethodSelector.vue` | import 与 `METHOD_ICONS` 末尾 | `...OTOK_METHOD_ICONS` | 各网络显示所在链的图标（TRON / BNB / POL / ETH），文件在 `src/assets/icons/otok/` |
| `frontend/src/components/payment/ProviderCard.vue` | `PROVIDER_KEY_LABELS` 末尾 | `otok_usdt: 'admin.settings.payment.providerOtokUsdt'` | 服务商卡片名称 |
| `frontend/src/views/admin/SettingsView.vue` | `allPaymentTypes` 末尾 | `{ value: "otok_usdt", ... }` | 「启用的服务商」开关 |
| 同上 | `providerKeyOptions` 末尾 | `{ value: "otok_usdt", ... }` | 新建服务商时可选 |
| `frontend/src/views/user/PaymentView.vue` | `paymentPhase === 'paying'` 模板 | 新增 `<OtokUsdtTransferPanel v-if=...>`，并给原 `<PaymentStatusPanel` 加一行 `v-else` | USDT 订单使用专用付款面板。上游面板倒计时一到就判定过期，金额也按 `$` 显示，不适合链上宽限期 |
| 同上 | 充值汇总卡片之后、提交按钮之前 | `<OtokUsdtQuote v-if=... :amount="totalAmount" />` | 显示预估 USDT |
| 同上 | 订阅手续费卡片之后、提交按钮之前 | `<OtokUsdtQuote v-if=... :amount="subTotalAmount" />` | 同上 |
| 同上 | import | 3 行 otok import | — |
| 同上 | `const feeRate = computed(...)` | 选中 USDT 方式时返回 0（**改写了上游 1 行**） | USDT 渠道单独计费，不显示全局手续费 |
| `frontend/src/views/admin/orders/AdminOrdersView.vue` | 订单详情弹窗「操作日志」之前 | `<OtokUsdtOrderInfo v-if=... />` | 链上信息与手动补单 |
| 同上 | import | 2 行 otok import | — |
| 同上 | `paymentTypeFilterOptions` 末尾 | `...OTOK_USDT_PAYMENT_TYPES.map(...)` | 按 USDT 网络筛选订单 |
| `frontend/src/router/index.ts` | import 与 404 路由之前 | `...otokRoutes` | USDT 到账记录页、联系方式配置页、降智检测配置页（`/admin/otok/quality`）、用户侧降智检测页（`/otok/quality`） |
| `frontend/src/components/layout/AppSidebar.vue` | 管理端「订单管理」子菜单末尾 | `{ path: '/admin/orders/usdt-transfers', ... }` | 菜单入口 |
| 同上 | import 区末尾 | `import { OtokContactMenuItem, OtokContactIcon, OtokQualityIcon, otokQualityMenuFlag } from '@/otok/sidebar'` | — |
| 同上 | 管理员「我的账户」区、普通用户区的 `router-link` 循环之后（各 1 行） | `<OtokContactMenuItem />` | 「联系我们」入口，未配置时不渲染 |
| 同上 | `adminNavItems`，「公告」之后 | `{ path: '/admin/otok/contact', ... }` | 后台「联系方式」配置页入口。不要挪到 security-audit 与 redeem 之间（`integrationSurface.spec.ts` 对那一段做源码切片断言） |
| 同上 | `buildSelfNavItems`，`...channelNavItems(),`（可用渠道 + 渠道状态，v0.2.31 上游抽成了函数）之后 | `{ path: '/otok/quality', ..., icon: OtokQualityIcon, featureFlag: otokQualityMenuFlag }` | 用户侧「降智检测」入口，普通用户菜单和管理员「我的账户」区都会出现。`otokQualityMenuFlag` 取值时自己触发一次 `/api/v1/otok/quality/items` 请求并缓存结果，没有可见条目（或还没加载完）时返回 `false`，菜单不显示 |
| 同上 | `adminNavItems`，「渠道管理」children 里「渠道监控」（v0.2.31 起是变量 `monitor,`）之后 | `{ path: '/admin/otok/quality', ..., icon: OtokQualityIcon }` | 后台「降智检测」配置页入口。不挂 `flagChannelMonitor`：新方案与渠道监控无关 |
| `frontend/src/i18n/locales/zh/index.ts`、`en/index.ts` | import 与 `export default` | `export default otokMergeLocale({ ...上游原样... }, otok)`（**改写了 2 行**） | 深合并 fork 文案。上游是浅展开，直接 `...otok` 会整块覆盖 `payment` 等对象 |
| `frontend/src/views/user/ChannelStatusView.vue` | V2 分支与 import | `<ChannelStatusV2View v-else />` 换成 `<OtokChannelStatusCardsView v-else />`，import 同步替换（**改写了上游 2 行**） | V2 模式下用户侧「渠道状态」改用 otok 卡片页。上游 `ChannelStatusV2View.vue` 本身未改动，还原这 2 行即可恢复 |
| `frontend/src/views/ModelPlazaView.vue` | import | `ModelPlazaContent` 的 import 改指向 `@/components/otok/modelPlaza/OtokModelPlazaContent.vue`（**改写了上游 1 行**） | 模型广场改为按平台展示（props 与上游组件相同，模板不用改）。上游 `components/modelPlaza/` 本身未改动，还原这 1 行即可恢复 |
| `frontend/src/views/user/__tests__/ChannelStatusView.mode.spec.ts` | V2 视图的 mock | mock 目标改为 `../otok/OtokChannelStatusCardsView.vue` | 适配上面的钩子 |
| `frontend/src/components/layout/__tests__/AppSidebar.channels.spec.ts` | `VersionBadge.vue` 的 mock 之后 | 1 行 `vi.mock('@/otok/sidebar', ...)`，把 fork 出口换成空组件、`otokQualityMenuFlag` 恒为 `false` | v0.2.31 上游新增的测试，挂载整个 `AppSidebar` 并把 `vue-i18n` mock 成只有 `useI18n`；fork 出口会经 `@/api/otok/*` 引入真实 API client（`createI18n`），不 mock 掉整个文件加载失败 |

说明：上游的 `components/admin/payment/AdminOrderDetail.vue` 当前没有被任何页面使用（后台订单详情是 `AdminOrdersView.vue` 内联的弹窗），所以没有改它。上游以后如果改用这个组件，需要把 `OtokUsdtOrderInfo` 移过去。

## CI

| 文件 | 说明 |
| --- | --- |
| `.github/workflows/otok-image.yml` | fork 新增文件，构建 GHCR 镜像 |
| `release.yml`、`cla.yml` | **未修改文件**，只在 GitHub 上执行 `gh workflow disable` |
