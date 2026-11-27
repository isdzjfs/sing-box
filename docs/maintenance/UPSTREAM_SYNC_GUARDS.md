# 上游同步时必须保持的本地行为

## 使用原则

这是本分支的维护清单。每次同步上游都读取本文件，识别受影响条目，再比较实现与运行相关回归测试。个人记忆和历史聊天用于找到清单；当前源码、测试和本文件共同提供审查依据。

用户约定：除非上游具有等价或更好的实现，否则以本地修复为准。“更好”需要覆盖下列行为，并给出正确性、并发安全、兼容性或有证据的性能收益；提交更新、代码更短或合并无冲突都不能单独证明更好。

本清单目前登记 2026-09-08 的 URLTest 修复、2026-09-29 的 TLS/连接诊断、DNS 诊断和 XHTTP 错误因果链修复，以及 2026-10-12 同步时适配的运行时订阅生命周期，尚未穷举分支的全部增强功能。未列出的本地功能也不得在同步中随意丢弃。

## 已核对的修复基线

- 内核：[047febf578f4133ca1bbebceae6ce3134cdc864a](https://github.com/isdzjfs/sing-box/commit/047febf578f4133ca1bbebceae6ce3134cdc864a)，父提交为本次上游同步 `c7f858aaf7bf1b07cc678e8d1e5598706ffa3565`。
- SenVPN：[36389f22ab129a75903c66a2ef2695183379d1bd](https://github.com/isdzjfs/SenVPN/commit/36389f22ab129a75903c66a2ef2695183379d1bd)，其 `core/libbox/version.properties` 在此基线固定到上述内核提交。
- 原修复任务报告：内核回归测试及竞态检测通过，SenVPN 246 项单元测试通过，生成了 x86_64 AAR 和调试 APK；未做真机验证。这是历史验证记录，不代替后续同步后的验证。
- TLS/连接诊断：[991215b112eb37112bb41010816bf56e657935b5](https://github.com/isdzjfs/sing-box/commit/991215b112eb37112bb41010816bf56e657935b5)。
- DNS 诊断：[5178cbe1b00d18116351ff3ef738cc2fb7850f7e](https://github.com/isdzjfs/sing-box/commit/5178cbe1b00d18116351ff3ef738cc2fb7850f7e)。
- XHTTP 关闭原因传播：[f0e9b402a852aaf5de69245060e5c13464ac0a00](https://github.com/isdzjfs/sing-box/commit/f0e9b402a852aaf5de69245060e5c13464ac0a00)。
- 哈希仅用于追溯修复，不要求以后固定在这些版本。更新内核仓库不等于更新 SenVPN 使用的 AAR 或部署到设备。

## URLTest 行为清单

以下条目均为有效约束。路径相对于本仓库；标有 `SenVPN` 的路径属于配套 Android 仓库。

| 编号 | 必须保持的行为与典型反例 | 主要实现入口 | 回归证据 |
| --- | --- | --- | --- |
| UT-01 | 成员刷新结束后，旧选择流程不得重新提交已经删除的节点。典型反例：`members=[current]`，最终却选回 `removed`。成员版本检查与提交必须在能阻止刷新穿插的锁范围内完成。 | `protocol/group/urltest.go` 的 `membersVersion`、`UpdateOutbounds`、`performUpdateCheck`、`applySelectedUpdate` | `protocol/group/urltest_regression_test.go`：`TestURLTestRefreshCannotRecommitRemovedMember`；保留 `urltest_test.go` 中连接代际和取消相关测试。 |
| UT-02 | 嵌套组的网络能力由当前有效成员递归决定；只有 TCP 的内层组不能赢得 UDP 选择。内层成员刷新后，外层仍能改用可用 UDP 备用节点；递归检查必须防止循环。 | `protocol/group/network.go` 的 `supportsNetwork`；`urltest.go` 的选择与拨号；`selector.go`；`route/route.go` 的 `resolveOutbound` | `protocol/group/urltest_regression_test.go`：`TestURLTestNestedTCPOnlyGroupMustNotWinUDPSelection`。 |
| UT-03 | 测速结果、失败状态、在途预约和等待必须按节点与规范化后的测试 URL 隔离。不同 URL 不能共享一次成功并跳过另一目标；等价 URL 可以共用。嵌套 URLTest 使用自己的测试 URL，Selector 继承父级目标。 | `common/urltest/urltest.go` 的 `NormalizeURL`、作用域键与预约；`protocol/group/network.go` 的 `URLTestHistoryScope`；`daemon/url_test_scheduler.go` | `TestURLTestDistinctProbeURLsMustNotReuseOtherTargetSuccess`；`common/urltest/urltest_test.go` 的 `TestHistoryStorageIsolatesTargetsAndReservations`、`TestHistoryStorageEquivalentURLsShareScope`。 |
| UT-04 | 负数 `interval` 和 `idle_timeout` 返回配置错误，不得进入 `time.NewTicker` 后 panic；零值继续表示使用默认值。 | `protocol/group/urltest.go` 的 `NewURLTestGroup` | `protocol/group/urltest_regression_test.go`：`TestURLTestNegativeIntervalMustBeRejected`。当前测试仅覆盖负 interval；负 idle timeout 由同一构造函数条件拒绝，触碰此判断时应补充对应回归场景。 |
| UT-05 | 冷启动尚未正式选中时，连接链仍能按 TCP/UDP 显示实际使用的 fallback。读取 `Now()` / `NowForNetwork()` 或连接元数据不得提交选择、推进连接中断代际。路由可通过 `Selected` 解析用于元数据和流转发的叶子，但普通 TCP/UDP 连接必须继续交给出站组处理，以保留拨号期间选择变化时的代际校验、取消和重试；不得把先解析出的叶子与稍后读取的新代际错误绑定。 | `adapter/experimental.go`、`adapter/outbound_group.go`；`protocol/group/urltest.go` 的 `NowForNetwork`、`Selected`、`DialContext`、`ListenPacket`；`route/route.go`；`common/interrupt/`；`common/dialer/default.go`；`common/trafficcontrol/tracker.go` | `TestURLTestNowMustDescribeColdStartDialFallback`、`TestURLTestRoutedConnectionUsesSelectionGeneration`；`route/route_group_dispatch_test.go` 的 `TestRouteDispatchesThroughResolvedGroup`；`common/dialer/outbound_chain_test.go` 的 `TestOutboundChainUsesNetworkSpecificSelection`；`common/trafficcontrol/tracker_test.go` 的 `TestTrackerMetadataUsesResolvedNetworkChain`。 |
| UT-06 | 延迟与容差相加必须使用不会发生 uint16 回绕的计算类型。当前 100 ms、候选 200 ms、容差 65400 ms 时，不能因溢出选中更慢节点。 | `protocol/group/urltest.go` 的 `selectFrom` | `protocol/group/urltest_regression_test.go`：`TestURLTestToleranceAdditionMustNotWrap`。 |
| UT-07 | 组测速必须等每个目标的新结果；完整快照中的旧成功不能提前结束本轮测速。序号与毫秒时间需要传到客户端，同一时间戳的不同结果仍可区分，旧结果不能覆盖较新结果。 | `adapter/experimental.go`；`common/urltest/urltest.go`；`daemon/started_service.proto`、`started_service.go`、`started_service_url_test_v2.go`；`experimental/libbox/command_types.go`、`manual_urltest.go`；SenVPN 的 `ProxyStateReducers.kt`、`UrlTestInterop.kt`、`OfflineUrlTestRunner.kt`、`ProxyModels.kt` | `TestHistoryStorageFailureAndRepeatedTimestampHaveDistinctSequences`、`TestHistoryStorageDoesNotReplaceCurrentWithOlderResult`；SenVPN `ProxyStateReducersTest` 的 `whole group waits for each new result even when full snapshots contain cached successes`。 |
| UT-08 | 失败与从未测试必须可区分。失败保留完成时间及结果序号，清除旧成功状态；旧快照不能把失败恢复为成功。单节点手动测速保持已有选择，这一行为不能被误当成待修 BUG。 | `common/urltest/urltest.go`；`daemon/started_service.go`；`experimental/clashapi/proxies.go`；`experimental/libbox/command_types.go`；SenVPN 的 `ProxyGroupMapper.kt`、`ProxyStateReducers.kt` | `daemon/url_test_regression_test.go` 的 `TestGroupSnapshotExposesLatestFailure`、`TestManualURLTestV2FailurePreservesSelection`；`TestHistoryStorageDoesNotRestoreOlderSuccessAfterNewerFailure`；SenVPN `ProxyGroupMapperTest`、`ProxyStateReducersTest` 的失败/旧快照及单节点选择测试。 |
| UT-09 | 在线完整运行时快照是成员列表的依据：订阅移除节点、组消失时应移除旧成员，同时保留配置中的组元数据。离线或单节点局部结果必须继续按局部更新合并，不能误删其他成员。 | 内核 `daemon/started_service.go` 的组快照、`protocol/group/selector.go` 与 `urltest.go` 的动态成员；SenVPN 的 `AndroidVpnRepository.kt`、`ProxyStateReducers.kt` | SenVPN `ProxyStateReducersTest` 的 `provider refresh removes vanished nodes and clears all nodes when group disappears`、`partial group update keeps missing result testing until it becomes timeout`、`runtime groups enrich configured groups without dropping empty groups`。 |

### 配套边界

- `daemon/started_service.proto` 的 `GroupItem.urlTestTimeMillis` / `urlTestSequence` 与 `URLTestItemV2Result.sequence` 及其生成代码、libbox 字段、SenVPN 映射必须一起核对。秒和毫秒不可混用；兼容旧字段的转换要保留。
- 成员刷新、测速去重、取消和连接代际的保护来自多次本地修复。不能只保留上表新测试而删掉 `protocol/group/urltest_test.go`、`selector_test.go` 中已有测试。
- UT-03 / UT-05 的补充约束：普通路由连接继续经组拨号，由 `URLTest.DialContext` / `ListenPacket` 根据实际失败的节点和测试 URL 清理可选结果，保留其他 URL 的结果及可见历史。2026-11-02 同步未采用上游 `5372a195b` 在连接管理器中按路由快照叶子清理通用历史的方案，因为本地组拨号已处理真实失败，快照叶子可能在重试期间过期。证据为 `TestRouteDispatchesThroughResolvedGroup`、`TestURLTestRoutedDialFailureInvalidatesOnlyOwnHistoryScope` 及既有拨号切换/重试测试。
- 2026-11-27 同步保留按测试 URL 存储的逐节点结果和预约。上游 `37fffa325` 在真实拨号失败后立即重选，父组必须沿用内层实际失败的节点，不能按重选后的叶子清理历史。调用方取消时保留可选结果。Selector 传回拨号时的成员，URLTest 在所属作用域处理一次。测速进度即时通知客户端，`route/reference.go` 的空闲连接管理在选择提交后更新。回归覆盖 `TestNestedURLTestDialFailureKeepsReplacementHistory`、`TestURLTestSelectorSwitchDuringFailedDial`、`TestProbeProgressPrecedesSelectionNotification` 和 `TestClosedURLTestDoesNotRestartTicker`。
- UT-05 的内部连接边界：`ContextForMultiplexSession` 和 DNS transport 会显式清除外部连接标记；内部连接应随其所属组切换关闭，但不得通过继承的 `ConnectionTracker` 把原始入站连接登记到内部会话的代际。入口为 `adapter/inbound.go`、`dns/client.go`、`common/interrupt/context.go` 和 URLTest 的 `newSelectedConn` / `newSelectedPacketConn`；回归为 `TestURLTestInternalSessionDoesNotRegisterInboundGeneration`。2026-11-02 同步的上游 `0164ce7b8` 与本地入站追踪结合后需此适配；该回归在适配前失败。
- SSH 复用的会话从服务上下文拨号。单个流取消后，共享握手仍受服务生命周期和 `C.TCPTimeout` 限制。超时连接不能进入会话缓存。入口为 `protocol/ssh/outbound.go`，回归为 `TestSharedSSHHandshakeUsesServiceTimeout`。
- UDP 解析拨号同时服务路由和节点地址展示。`common/dialer/resolve.go` 的 `ListenPacketWithDestination` 对域名返回实际选中 IP，对 IP 字面量返回空解析地址。两条路径成功时都记录服务器 IP。回归为 `TestListenPacketWithDestinationRecordsServerAddress`。
- PP-01 / UT-09 的空组边界：接受上游 `c90ccd753` 的重复标签检查，但订阅 URLTest 允许初始成员为空并在运行时填充。回归为 `TestURLTestRejectsDuplicateTagsButAllowsEmptyProviderGroup` 及根目录订阅启动/刷新测试。
- 上游的 `References()`、选择变化通知、空闲连接管理应与本地修复同时保留。恢复本地旧文件不能连带删掉已经接受的上游功能。
- 2026-09-23 的上游同步把 `adapter.OutboundGroup` 改为 `Selected(network)` 和 `AttachConnection`，路由在进入连接管理器前解析完整出站链。后续审查发现，把普通 TCP/UDP 连接直接交给该叶子会绕过 `URLTest.DialContext` / `ListenPacket` 的拨号代际校验，且 `Selected` 与 `AttachConnection` 分离时可能把旧叶子登记到新代际。普通连接现仅把解析链用于元数据，实际拨号仍交给顶层组；流转发继续使用解析出的 `FlowOutbound`。`TrackerMetadata` 从 `InboundContext.OutboundChain` 读取路由时快照。继续修改这些入口时，要同时检查冷启动 fallback、刷新竞态、拨号中切换及已路由连接的中断行为。
- SenVPN 对应源代码在 `app/src/main/java/com/senvpn/android/`，测试在 `app/src/test/java/com/senvpn/android/`。核对界面结果时必须追踪内核字段到这些消费端，不能只看 Go 代码。
- libbox 平台接口兼容：2026-11-02 接受上游通过平台 `FindConnectionOwner` 查询连接所属应用的流程及 Android procfs 查询修复，但保留未调用的 `PlatformInterface.UseProcFS()` 声明。SenVPN 的 `VpnPlatformInterface.kt` 仍覆盖此方法；直接删除会使其在新 AAR 下无法编译。移除兼容声明前须同时迁移消费端，不能恢复已经取消的旧查询分支。

## 网络诊断与错误因果链行为清单

这些条目保护的是诊断能力和错误传播语义，不要求日志文本、函数名或实现结构永远不变。上游实现只有在保留原始错误因果链、提供等价或更完整的安全上下文，并通过对应回归场景时，才可替代本地实现。

| 编号 | 必须保持的行为与典型反例 | 主要实现入口 | 回归证据 |
| --- | --- | --- | --- |
| OBS-01 | TLS 握手失败必须保留底层错误，并提供远端、服务端名称、SNI 状态、TLS 引擎、ClientHello、版本范围、ALPN 与启用能力等可操作上下文。连接握手及上传/下载关闭错误必须能区分路由组与实际选中节点，并保留目标、协议、路由链和远端地址。来自配置、嗅探或标签的值必须单行、带引号且限长，不得记录证书私钥、认证头、完整请求体等敏感内容。为采集实际选择而附加到 Selector/URLTest 连接的元数据不得改变连接代际、取消、中断或重试行为。典型反例：错误退化为裸 `tls: protocol version not supported`，或只记录组标签而无法识别实际节点。 | `common/tls/client.go` 及各 TLS 客户端包装；`route/conn.go`；`common/interrupt/conn.go`；`protocol/group/selector.go`、`urltest.go` | `common/tls/client_diagnostics_test.go`：`TestClientHandshakeErrorIncludesSafeContext`、`TestClientHandshakeContextShowsUnsetVersionLimits`、`TestClientHandshakeContextShowsOmittedSNIForIPAddress`；`route/conn_diagnostics_test.go`：`TestFormatConnectionDiagnostics`、`TestFormatConnectionDiagnosticsUsesCapturedRemoteAddress`、`TestConnectionDiagnosticFieldIsSingleLineAndBounded`；`protocol/group/selector_test.go`：`TestSelectorDialReportsSelectedOutbound`；同时保留 Selector/URLTest 的连接代际与中断测试。 |
| OBS-02 | DNS 错误必须保留底层错误，并在可用时给出查询、DNS transport 类型/标签、网络、入站、来源、目标和原始目标。TCP、HTTPS 与 HTTP/3 路径必须区分长度读取、载荷读取、打包、请求创建、往返、响应体读取、解包和响应写回等阶段；畸形或截断报文需包含已声明/实际长度。日志字段必须单行、带引号且限长，不得输出 HTTP 认证头或响应体等敏感内容。典型反例：`process DNS packet: unexpected EOF` 或 `exchange failed`，无法判断失败查询、上游和处理阶段。 | `dns/client.go`；`dns/transport/https.go`、`tcp.go`、`quic/http3.go`；`protocol/dns/handle.go`；`route/dns.go`；`service/resolved/service.go` | `dns/client_diagnostics_test.go`：`TestExchangeToTransportErrorIncludesQueryAndTransport`；`dns/transport/message_diagnostics_test.go`：`TestReadMessageReportsTruncatedPayloadStage`、`TestReadMessageReportsUnpackStage`；`protocol/dns/handle_diagnostics_test.go`：`TestHandleStreamDNSRequestReportsTruncatedRequestContext`；`route/dns_diagnostics_test.go`：`TestFormatDNSPacketContext`。 |
| XHTTP-01 | 本地主动关闭 XHTTP 连接时，阻塞中的下载读取必须收到可识别为关闭/取消的错误，不能泄漏底层 HTTP/2 `response body closed` 并误报为远端故障。stream-up 与 packet-up 的后到上传失败必须携带上传阶段和原始原因，传播到下载读取侧并释放连接；本地关闭不得反向当作上传失败。典型反例：真实上传错误被后续的 `http2: response body closed` 覆盖，或正常停用连接产生错误级日志。 | `transport/v2rayxhttp/client.go` 的上传监视与 packet-up 回调；`transport/v2rayxhttp/conn.go` 的 `waitReadCloser` / `CloseWithError` | `transport/v2rayxhttp/conn_test.go`：`TestWaitReadCloserMapsLocalClose`、`TestMonitorStreamUploadPropagatesFailure`、`TestMonitorStreamUploadIgnoresLocalClose`。 |
| XHTTP-02 | 服务端关闭连接、允许 HTTP handler 返回前，必须等当前响应写入与 flush 完成；关闭后的写入不得再访问 `ResponseWriter`。典型反例：下载请求取消时，`net/http` 的 `finishRequest` / `finalFlush` 与转发协程的 `Write` / `Flush` 并发访问同一 writer。 | `transport/v2rayxhttp/server.go` 的 `serverHTTPConn.Write` / `Close` 与下载 handler | `transport/v2rayxhttp/server_conn_test.go`：`TestServerHTTPConnCloseWaitsForResponseFlush`；保留 `TestXHTTPPacketUp` 并执行竞态检测。 |

### 配套边界

- `OBS-01` 跨越 TLS、路由和出站组连接包装。只保留日志格式而丢失实际选中节点追踪不算等价；只保留节点追踪而破坏 UT-01、UT-05 等代际/中断约束也不算等价。
- `OBS-01` 也覆盖 TCP 前缀写入。前缀须先于已缓存的入站数据发出。失败时，错误保留底层原因、路由组、实际选中节点及拨号时取得的远端地址，日志不得包含前缀内容。入口为 `route/conn.go`，回归为 `TestTCPPrefixPrecedesBufferedPayload` 和 `TestTCPPrefixFailureKeepsSelectedOutboundAndCause`。
- DNS 动态获取的 ECH 配置按握手取得快照。刷新缓存时，正在进行的 TLS 或 QUIC 握手应继续使用原配置。2026-11-18 同步中，上游 `9d3a1825d` 的 QUIC 路径把可变配置交给了调用方。`common/tls/ech.go` 和 `ech_quic.go` 现从锁内取得副本。`TestECHRefreshKeepsInFlightQUICConfig` 在适配前读到了后一轮的配置，使用 `with_quic` 标签运行。
- 2026-11-27 采用上游 `0cdfc45e2` 的 `ECHClientConfig.handshakeConfig` 替代原来的锁内配置复制。不同握手各自克隆 TLS 配置，按查询名称共享缓存；保留 `TestECHRefreshKeepsInFlightQUICConfig` 的两次握手断言。XHTTP 的 HTTP/3 拨号也要经 `sing-quic.DialEarly` 取得当次 ECH 配置，回归为 `TestXHTTPHTTP3DialUsesDynamicECHResolver`。
- 上游重写历史撤下了 TCP 前缀选项。本分支继续支持 `route`、`route-options` 和显式出站的 `bypass`，保留配置解析、预匹配、写入顺序及失败诊断。路由 `fallback_delay` 同时接受新时长字符串和已有配置使用的纳秒整数，见 `TestRouteFallbackDelayAcceptsDurationAndLegacyNanoseconds`。
- `OBS-02` 的上下文由 DNS 入站、路由和 transport 分层补充。避免在多层重复拼接同一字段，但不能因此退化为只有最外层的通用错误。
- TCP DNS 的读取循环移到 `protocol/dns.NewDNSConnection`。同一连接的响应写入串行，压缩后的实际报文长度用于帧头；截断请求保留底层错误以及声明和实收长度。原截断回归继续覆盖新的生产入口。
- `XHTTP-01` 是并发关闭与错误传播修复，不是单纯修改日志文案。审查 `OpenStream` 返回值、请求体生命周期、pipe/wait reader、HTTP/2/HTTP/3 客户端或 XMux 清理顺序时，都要运行对应回归测试并核对原始错误是否仍可通过 `errors.Is` 识别。
- XHTTP 分离下载配置同时指定 TLS 和 `domain_resolver` 时，下载端的 ECH 查询须使用指定的解析器。入口为 `transport/v2rayxhttp/client.go` 的 `newDownloadEndpoint`，回归为 `TestXHTTPDownloadECHUsesDownloadResolver`。

## 订阅刷新与生命周期行为清单

| 编号 | 必须保持的行为与典型反例 | 主要实现入口 | 回归证据 |
| --- | --- | --- | --- |
| PP-01 | 运行时订阅仍可新增、替换和移除出站，并更新组成员与依赖。稳定包装器替换目标时，旧目标的 scope 必须及时释放；替换启动失败时释放候选，保留当前目标。关闭与发布须串行，关闭后不得接受新出站。普通出站与端点须按注册身份区分，不能仅以接口断言判断：新的 `Lifecycle` 使普通出站也结构性满足 `Endpoint`。 | `adapter/outbound/manager.go` 的 `Start`、`Add`、`Create`、`Remove`；`proxyprovider/manager.go` 的 `publish`、`startProviderOutbound`；`proxyprovider/outbound.go`；`box.go` 的启动与关闭顺序 | `adapter/outbound/manager_test.go` 的 `TestManagerRuntimeOutboundScopes`、`TestManagerFailedRuntimeStartupReleasesScope`、`TestManagerRejectedRemovalKeepsDependentOutbound`、`TestManagerRuntimeCreateReplacesScopedOutbound`、`TestManagerRuntimeAddRemoveDuringShutdown`；`proxyprovider/outbound_lifecycle_test.go`；根目录 `proxy_provider_start_test.go` 的启动、刷新和旧快照保留测试。 |

- 2026-10-12 同步接受上游 `a691a4402` 的 `Start(stage, scope)` 与逆序资源清理，并保留本地运行时管理能力。上游 `a364ff479` 删除的是其未实现的热重载接口；本地 `proxyprovider` 已使用这些能力，不能同步删除。出站管理器以独立 scope 管理可移除的节点，订阅包装器以独立 scope 管理可替换的目标，避免长期保留已废弃对象的清理回调。
- 2026-11-27 同步在建箱时校验出站依赖，每个启动阶段按当时注册的成员排序，关闭时先释放依赖其他节点的出站。订阅仍可在初始化后加入成员，独立 scope 和端点登记身份继续生效。见 `TestManagerOrdersCurrentMembersAtEveryStage` 及原运行时增删回归。
- 涉及这些路径时运行上述回归与订阅刷新测试，并对 `adapter/outbound`、`proxyprovider`、`protocol/group` 执行竞态检测。UT-01 至 UT-09 的组成员、选择与结果契约仍同时适用。

## 每次上游同步的检查流程

1. 检查工作区、当前分支和 remotes；记录本地 HEAD 与 fetch 前的 `upstream/testing`。保护无关的未提交改动。
2. Fetch 后先计算真实上游增量。普通历史可用 `git diff --name-status HEAD...upstream/testing`；历史重写时结合 `git log --cherry-mark --right-only HEAD...upstream/testing`、merge-base 和旧/新上游的 `git range-diff`。不要把所有右侧提交都当成新功能。
3. 对照下列观察范围及每条行为，检查上游是否改变实现、调用方、接口、依赖或测试。涉及文件没有冲突也要审查；观察范围只是入口，不是排除其他间接影响的白名单。
4. 对受影响条目标注 `保留本地`、`语义合并` 或 `上游等价/更好替代`。证据不足时保留本地行为；采纳新实现时保留或迁移原回归场景。
5. 根据影响运行下面的检查。失败先区分行为退化与环境问题，不通过删除断言、修改期望或停用测试来完成同步。
6. 在合并说明或同步报告中简要列出受影响编号、决策、测试及限制。实现入口变化或有新的 BUG 修复时，同步维护本文件；已替代条目记录替代提交与证据，不直接抹去背景。

### 必查范围

```text
protocol/group/                 common/urltest/
adapter/outbound_group.go      adapter/outbound.go
adapter/experimental.go        adapter/outbound/
common/dialer/                 common/trafficcontrol/
common/tls/                    common/interrupt/
daemon/started_service*        daemon/url_test*
experimental/libbox/           experimental/clashapi/
proxyprovider/                 option/group.go
route/reference*               route/route.go
route/conn.go                  route/dns.go
dns/                           protocol/dns/
service/resolved/              transport/v2rayxhttp/
go.mod                         go.sum
```

依赖升级也要检查：`sing` 的并发/observable 工具、传输层复用与取消行为改变，可能在这些本地文件完全没有 diff 的情况下影响 URLTest。

## 验证命令与范围

仅修改本维护文件或 `AGENTS.md` 时，核对路径、测试名称、链接和 Git 忽略规则即可，无需重跑内核与 Android 构建。

同步触及上述实现或可能影响它们的依赖时，从本仓库根目录运行对应包测试；下列命令覆盖已登记的内核链路：

```powershell
$env:GOCACHE = Join-Path $env:TEMP 'codex-sing-box-gocache'
go test ./protocol/group ./common/urltest ./daemon ./common/dialer ./common/trafficcontrol ./experimental/clashapi ./experimental/libbox ./proxyprovider -count=1
```

涉及成员版本、选择提交、历史预约或结果发布等并发行为时，另在可用的 race 环境执行：

```powershell
go test -race ./protocol/group ./common/urltest ./daemon -count=1
```

同步触及网络诊断或错误因果链入口时，按实际影响运行：

```powershell
go test ./common/tls ./route ./dns ./dns/transport/... ./protocol/dns ./service/resolved ./transport/v2rayxhttp ./protocol/group -count=1
```

修改 XHTTP 上传监视、关闭顺序、wait reader 或出站选择连接包装等并发路径时，另在可用的 race 环境执行：

```powershell
go test -race ./transport/v2rayxhttp ./protocol/group -count=1
```

涉及动态 ECH、TCP 前缀或共享 SSH 握手时，以下命令可覆盖带 QUIC 的配置快照及对应的连接回归。

```powershell
go test -race -tags with_quic,with_utls ./common/tls ./common/dialer ./route ./protocol/ssh ./transport/v2rayxhttp -count=1
```

接口或依赖有变化时按实际影响扩展到主模块全量测试、`test/` 独立模块编译、Linux/Android 编译。修改 proto 时使用项目生成器重生成，不能手改 protobuf 描述符。

涉及 UT-07 至 UT-09 的跨端契约时，还要在兼容的新 AAR 下检查 SenVPN 的 `ProxyStateReducersTest`、`ProxyGroupMapperTest`、编译与相关调用方。不要把旧 AAR 上通过的测试当作新内核兼容证明；更新 SenVPN 的版本固定和发布按当次任务范围执行。

文档和指令负责提醒检查；回归测试负责验证已知场景。它们都不能替代语义审查，也不构成真机、路由器或生产网络验证。
