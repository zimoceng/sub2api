package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// invalid_encrypted_content 失效密文 lineage。
//
// 上游判定某轮请求中的加密 reasoning/compaction 项不可解后，同一失效密文会随
// 客户端维护的会话历史在后续每一轮重新出现，重复触发"整包被拒→剥离→重试/
// 重连"。这里按会话记录已被上游拒绝过的 encrypted_content 摘要
// （OpenAIWSStateStore，带 TTL 与容量自保护）；后续请求进场时仅剥离摘要命中
// 的项，新生成的密文摘要不同，不会被误删。

const openAIWSFallbackReasonInvalidEncryptedContent = "invalid_encrypted_content"

// openAIWSIngressSessionHashContextKey 在 gin context 中携带 ingress 会话哈希，
// 供 HTTP bridge turn 内的 lineage 记录复用同一会话键。
const openAIWSIngressSessionHashContextKey = "openai_ws_ingress_session_hash"

func openAIEncryptedContentDigest(encrypted string) string {
	sum := sha256.Sum256([]byte(encrypted))
	return hex.EncodeToString(sum[:])
}

// openAIEncryptedLineageItemType 限定 lineage 覆盖的项类型，与剥离端
// sanitizeEncryptedReasoningInputItem 能处理的类型对称；其他类型即使携带
// encrypted_content 也不收摘要，避免记入永远剥不掉的摘要后每轮空转解码。
func openAIEncryptedLineageItemType(itemType string) bool {
	switch strings.TrimSpace(itemType) {
	case "reasoning", "compaction", "compaction_summary":
		return true
	default:
		return false
	}
}

var openAIEncryptedContentKeyBytes = []byte("encrypted_content")

// openAIEncryptedContentOwnerID 返回账号在 encrypted_content 事前归属追踪中的规范主体 ID：
//   - nil 或非 OpenAI 账号返回 0（不参与追踪与预剥离）；
//   - 影子账号（IsShadow()）与父账号共享同一套上游凭据，统一归属父账号 ID；
//   - 其余 OpenAI 账号返回自身 account.ID（<=0 返回 0）。
//
// 签发登记与发前校验共用此纯函数，确保 100% 同口径。
func openAIEncryptedContentOwnerID(account *Account) int64 {
	if account == nil || !account.IsOpenAI() {
		return 0
	}
	if account.IsShadow() && account.ParentAccountID != nil && *account.ParentAccountID > 0 {
		return *account.ParentAccountID
	}
	if account.ID <= 0 {
		return 0
	}
	return account.ID
}

// openAIEncryptedContentOwnerTTL 返回密文归属记录的默认 TTL：
// 取 max(s.openAIWSSessionStickyTTL(), 24h)，彻底避免超 2h 马拉松会话因归属过期撞 400。
func (s *OpenAIGatewayService) openAIEncryptedContentOwnerTTL() time.Duration {
	ttl := s.openAIWSSessionStickyTTL()
	if ttl < openAIEncryptedContentOwnerDefaultTTL {
		ttl = openAIEncryptedContentOwnerDefaultTTL
	}
	return ttl
}

// collectOpenAIEncryptedContentDigestsRaw 收集 input 中 lineage 覆盖类型所携
// 密文的摘要。payload 须遵守 replay 所有权不变式（零拷贝视图解析）。
func collectOpenAIEncryptedContentDigestsRaw(payload []byte) []string {
	if len(payload) == 0 || !bytes.Contains(payload, openAIEncryptedContentKeyBytes) {
		return nil
	}
	input := gjson.Get(openAIWSPayloadStringView(payload), "input")
	if !input.Exists() {
		return nil
	}
	var digests []string
	appendItem := func(item gjson.Result) {
		if !openAIEncryptedLineageItemType(item.Get("type").String()) {
			return
		}
		encrypted := item.Get("encrypted_content")
		if encrypted.Type == gjson.String && encrypted.String() != "" {
			digests = append(digests, openAIEncryptedContentDigest(encrypted.String()))
		}
	}
	if input.IsArray() {
		input.ForEach(func(_, item gjson.Result) bool {
			appendItem(item)
			return true
		})
		return digests
	}
	if input.IsObject() {
		appendItem(input)
	}
	return digests
}

// openAIHandoffCheckpointLookup 按被剥离的他号 compaction 密文摘要查询缓存的明文交班摘要。
type openAIHandoffCheckpointLookup func(digest string) string

// stripOpenAIInvalidEncryptedContentItems 剥离 input 中摘要命中 invalid 的密文
// 项，剥离语义与 trimOpenAIEncryptedReasoningItems 对齐：reasoning 仅剥
// encrypted_content（连带 content:null 清理与空骨架删除），compaction/
// compaction_summary 整项删除。返回被改写的项数。
func stripOpenAIInvalidEncryptedContentItems(reqBody map[string]any, invalid map[string]struct{}) int {
	stripped, _ := stripOpenAIInvalidEncryptedContentItemsWithHandoff(reqBody, invalid, nil)
	return stripped
}

// stripOpenAIInvalidEncryptedContentItemsWithHandoff 在剥离他号 compaction /
// compaction_summary 项时可选按 handoffLookup 原位替换为标准中性 developer 交班消息；
// handoffLookup == nil 时与原剥离语义 100% 一致。
func stripOpenAIInvalidEncryptedContentItemsWithHandoff(
	reqBody map[string]any,
	invalid map[string]struct{},
	handoffLookup openAIHandoffCheckpointLookup,
) (int, int) {
	if len(reqBody) == 0 || len(invalid) == 0 {
		return 0, 0
	}
	inputValue, has := reqBody["input"]
	if !has {
		return 0, 0
	}
	stripped := 0
	injected := 0
	var injectedTexts map[string]struct{}

	stripItem := func(item any, existingSlice []any) (next any, changed bool, keep bool, wasInjected bool) {
		inputItem, ok := item.(map[string]any)
		if !ok {
			return item, false, true, false
		}
		encrypted, ok := inputItem["encrypted_content"].(string)
		if !ok || encrypted == "" {
			return item, false, true, false
		}
		digest := openAIEncryptedContentDigest(encrypted)
		if _, hit := invalid[digest]; !hit {
			return item, false, true, false
		}
		if handoffLookup != nil {
			itemType, _ := inputItem["type"].(string)
			if isOpenAICompactionItemType(itemType) {
				if checkpointText := formatOpenAIHandoffCheckpointText(handoffLookup(digest)); checkpointText != "" {
					_, alreadyInjected := injectedTexts[checkpointText]
					if !alreadyInjected && !inputItemsContainHandoffCheckpoint(existingSlice, checkpointText) {
						if injectedTexts == nil {
							injectedTexts = make(map[string]struct{}, 2)
						}
						injectedTexts[checkpointText] = struct{}{}
						return buildOpenAIHandoffCheckpointDeveloperMessage(checkpointText), true, true, true
					}
					return nil, true, false, false
				}
			}
		}
		nextItem, itemChanged, itemKeep := sanitizeEncryptedReasoningInputItem(item)
		return nextItem, itemChanged, itemKeep, false
	}
	switch input := inputValue.(type) {
	case []any:
		filtered := make([]any, 0, len(input))
		for _, item := range input {
			nextItem, changed, keep, wasInjected := stripItem(item, input)
			if changed {
				stripped++
			}
			if wasInjected {
				injected++
			}
			if !keep {
				continue
			}
			filtered = append(filtered, nextItem)
		}
		if stripped == 0 {
			return 0, 0
		}
		if len(filtered) == 0 {
			delete(reqBody, "input")
			return stripped, injected
		}
		reqBody["input"] = filtered
		return stripped, injected
	case map[string]any:
		nextItem, changed, keep, wasInjected := stripItem(input, nil)
		if !changed {
			return 0, 0
		}
		if wasInjected {
			injected = 1
		}
		if !keep {
			delete(reqBody, "input")
			return 1, injected
		}
		nextMap, ok := nextItem.(map[string]any)
		if !ok {
			return 0, 0
		}
		reqBody["input"] = nextMap
		return 1, injected
	default:
		return 0, 0
	}
}

// openAIRawPayloadHasInvalidEncryptedContent 探测 raw payload 是否携带命中
// invalid 摘要的密文项；零命中的常态路径不做任何改写。payload 须遵守 replay
// 所有权不变式（零拷贝视图解析）。
func openAIRawPayloadHasInvalidEncryptedContent(payload []byte, invalid map[string]struct{}) bool {
	if len(payload) == 0 || len(invalid) == 0 {
		return false
	}
	input := gjson.Get(openAIWSPayloadStringView(payload), "input")
	if !input.Exists() {
		return false
	}
	hit := false
	checkItem := func(item gjson.Result) bool {
		encrypted := item.Get("encrypted_content")
		if encrypted.Type != gjson.String || encrypted.String() == "" {
			return false
		}
		_, matched := invalid[openAIEncryptedContentDigest(encrypted.String())]
		return matched
	}
	if input.IsArray() {
		input.ForEach(func(_, item gjson.Result) bool {
			if checkItem(item) {
				hit = true
				return false
			}
			return true
		})
		return hit
	}
	if input.IsObject() {
		return checkItem(input)
	}
	return false
}

// stripOpenAIInvalidEncryptedContentFromReplayItems 对 replay 历史序列做同款
// 剥离。有改动时返回新头数组，命中项以重写后的新正文整体替换（遵守 replay
// 所有权不变式，原正文不被修改）；未命中时原样返回。
func stripOpenAIInvalidEncryptedContentFromReplayItems(items []json.RawMessage, invalid map[string]struct{}) ([]json.RawMessage, int) {
	next, stripped, _ := stripOpenAIInvalidEncryptedContentFromReplayItemsWithHandoff(items, invalid, nil)
	return next, stripped
}

func stripOpenAIInvalidEncryptedContentFromReplayItemsWithHandoff(
	items []json.RawMessage,
	invalid map[string]struct{},
	handoffLookup openAIHandoffCheckpointLookup,
) ([]json.RawMessage, int, int) {
	if len(items) == 0 || len(invalid) == 0 {
		return items, 0, 0
	}
	hit := false
	for _, item := range items {
		encrypted := gjson.Get(openAIWSPayloadStringView(item), "encrypted_content")
		if encrypted.Type != gjson.String || encrypted.String() == "" {
			continue
		}
		if _, matched := invalid[openAIEncryptedContentDigest(encrypted.String())]; matched {
			hit = true
			break
		}
	}
	if !hit {
		return items, 0, 0
	}
	stripped := 0
	injected := 0
	var injectedTexts map[string]struct{}
	next := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		var decoded map[string]any
		if err := decodeOpenAIJSONUseNumber(item, &decoded); err != nil {
			next = append(next, item)
			continue
		}
		encrypted, ok := decoded["encrypted_content"].(string)
		if !ok || encrypted == "" {
			next = append(next, item)
			continue
		}
		digest := openAIEncryptedContentDigest(encrypted)
		if _, matched := invalid[digest]; !matched {
			next = append(next, item)
			continue
		}
		if handoffLookup != nil {
			itemType, _ := decoded["type"].(string)
			if isOpenAICompactionItemType(itemType) {
				if checkpointText := formatOpenAIHandoffCheckpointText(handoffLookup(digest)); checkpointText != "" {
					_, alreadyInjected := injectedTexts[checkpointText]
					if !alreadyInjected && !replayItemsContainHandoffCheckpoint(items, checkpointText) {
						rebuilt, err := marshalOpenAIUpstreamJSON(buildOpenAIHandoffCheckpointDeveloperMessage(checkpointText))
						if err == nil {
							if injectedTexts == nil {
								injectedTexts = make(map[string]struct{}, 2)
							}
							injectedTexts[checkpointText] = struct{}{}
							stripped++
							injected++
							next = append(next, json.RawMessage(rebuilt))
							continue
						}
					} else {
						stripped++
						continue
					}
				}
			}
		}
		nextItem, changed, keep := sanitizeEncryptedReasoningInputItem(decoded)
		if !changed {
			next = append(next, item)
			continue
		}
		stripped++
		if !keep {
			continue
		}
		rebuilt, err := marshalOpenAIUpstreamJSON(nextItem)
		if err != nil {
			next = append(next, item)
			stripped--
			continue
		}
		next = append(next, json.RawMessage(rebuilt))
	}
	if stripped == 0 {
		return items, 0, 0
	}
	return next, stripped, injected
}

// stripOpenAIInvalidEncryptedContentRaw 是 raw JSON 版剥离：先零成本探测，命中
// 才解码改写重编码。返回改写后的 payload 与剥离项数；未命中时原样返回。
func stripOpenAIInvalidEncryptedContentRaw(payload []byte, invalid map[string]struct{}) ([]byte, int, error) {
	rebuilt, stripped, _, err := stripOpenAIInvalidEncryptedContentRawWithHandoff(payload, invalid, nil)
	return rebuilt, stripped, err
}

func stripOpenAIInvalidEncryptedContentRawWithHandoff(
	payload []byte,
	invalid map[string]struct{},
	handoffLookup openAIHandoffCheckpointLookup,
) ([]byte, int, int, error) {
	if !openAIRawPayloadHasInvalidEncryptedContent(payload, invalid) {
		return payload, 0, 0, nil
	}
	var decoded map[string]any
	if err := decodeOpenAIJSONUseNumber(payload, &decoded); err != nil {
		return payload, 0, 0, err
	}
	stripped, injected := stripOpenAIInvalidEncryptedContentItemsWithHandoff(decoded, invalid, handoffLookup)
	if stripped == 0 {
		return payload, 0, 0, nil
	}
	rebuilt, err := marshalOpenAIUpstreamJSON(decoded)
	if err != nil {
		return payload, 0, 0, err
	}
	return rebuilt, stripped, injected, nil
}

// markOpenAIWSInvalidEncryptedContentLineage 把本次被上游拒绝的密文摘要写入
// 会话 lineage。digests 须在剥离前收集。
func (s *OpenAIGatewayService) markOpenAIWSInvalidEncryptedContentLineage(groupID int64, sessionHash string, digests []string) {
	if s == nil || len(digests) == 0 || strings.TrimSpace(sessionHash) == "" {
		return
	}
	stateStore := s.getOpenAIWSStateStore()
	if stateStore == nil {
		return
	}
	stateStore.MarkSessionInvalidEncryptedContent(groupID, sessionHash, digests, s.openAIWSSessionStickyTTL())
}

// sessionInvalidEncryptedContentDigests 返回会话已知失效密文摘要；全局无记录
// 时（常态）零成本返回 nil。
func (s *OpenAIGatewayService) sessionInvalidEncryptedContentDigests(groupID int64, sessionHash string) map[string]struct{} {
	if s == nil || strings.TrimSpace(sessionHash) == "" {
		return nil
	}
	stateStore := s.getOpenAIWSStateStore()
	if stateStore == nil || !stateStore.HasAnySessionInvalidEncryptedContent() {
		return nil
	}
	return stateStore.GetSessionInvalidEncryptedContentDigests(groupID, sessionHash)
}

// openAIWSLineageSessionHashFromContext 取 lineage 会话键：优先 ingress 循环
// 写入的会话哈希（与读取侧同键），否则按请求体派生。
func (s *OpenAIGatewayService) openAIWSLineageSessionHashFromContext(c *gin.Context, body []byte) string {
	if c != nil {
		if fromCtx := strings.TrimSpace(c.GetString(openAIWSIngressSessionHashContextKey)); fromCtx != "" {
			return fromCtx
		}
	}
	return s.GenerateSessionHash(c, body)
}

// markOpenAIWSInvalidEncryptedContentLineageFromPayload 在上游以
// invalid_encrypted_content 拒绝 payload 时记录其密文摘要并输出观测日志。
func (s *OpenAIGatewayService) markOpenAIWSInvalidEncryptedContentLineageFromPayload(
	c *gin.Context,
	payload []byte,
	logKey string,
	accountID int64,
	turn int,
) {
	digests := collectOpenAIEncryptedContentDigestsRaw(payload)
	if len(digests) == 0 {
		return
	}
	s.markOpenAIWSInvalidEncryptedContentLineage(
		getOpenAIGroupIDFromContext(c),
		s.openAIWSLineageSessionHashFromContext(c, payload),
		digests,
	)
	logOpenAIWSModeInfo("%s account_id=%d turn=%d digests=%d", logKey, accountID, turn, len(digests))
}

// stripSessionInvalidEncryptedContentLogged 对 payload 执行会话失效密文剥离并
// 输出观测日志（logKey / logKey+"_skip"），返回（可能已替换的）payload 与剥离
// 项数；未命中或剥离失败时原样返回。
func (s *OpenAIGatewayService) stripSessionInvalidEncryptedContentLogged(
	payload []byte,
	invalid map[string]struct{},
	logKey string,
	accountID int64,
	turn int,
) ([]byte, int) {
	strippedPayload, strippedCount, stripErr := stripOpenAIInvalidEncryptedContentRaw(payload, invalid)
	if stripErr != nil {
		logOpenAIWSModeInfo(
			"%s_skip account_id=%d turn=%d reason=strip_error cause=%s",
			logKey,
			accountID,
			turn,
			truncateOpenAIWSLogValue(stripErr.Error(), openAIWSLogValueMaxLen),
		)
		return payload, 0
	}
	if strippedCount > 0 {
		s.RecordOpenAIEncryptedContentStrip(strippedCount)
		logOpenAIWSModeInfo(
			"%s account_id=%d turn=%d stripped_items=%d",
			logKey,
			accountID,
			turn,
			strippedCount,
		)
	}
	return strippedPayload, strippedCount
}

// collectOpenAIResponseEncryptedContentDigestsRaw 从上游 Responses 输出载荷中零开销
// 提取 lineage 覆盖项（reasoning / compaction / compaction_summary）的 encrypted_content
// 摘要（去重）。
//
// 支持以下输出形态：
//   - 直接 item 对象（{"type":"reasoning"|"compaction"|"compaction_summary","encrypted_content":"..."}）
//   - SSE 事件 response.output_item.added / response.output_item.done（item）
//   - 终态事件 response.completed / response.done / response.incomplete（response.output[] / output[]）
//   - 非流式 Responses 与 /v1/responses/compact JSON（无顶层 type，查 output[] / response.output[] / item）
//
// 严格不扫描 input / response.input，避免误将请求回显的旧密文归属到当前账号。
func collectOpenAIResponseEncryptedContentDigestsRaw(payload []byte) []string {
	if len(payload) == 0 || !bytes.Contains(payload, openAIEncryptedContentKeyBytes) {
		return nil
	}
	root := gjson.Parse(openAIWSPayloadStringView(payload))
	if !root.IsObject() {
		return nil
	}

	var digests []string
	var seen map[string]struct{}
	appendItem := func(item gjson.Result) {
		if !item.IsObject() {
			return
		}
		if !openAIEncryptedLineageItemType(item.Get("type").String()) {
			return
		}
		encrypted := item.Get("encrypted_content")
		if encrypted.Type != gjson.String || encrypted.String() == "" {
			return
		}
		digest := openAIEncryptedContentDigest(encrypted.String())
		if seen == nil {
			seen = make(map[string]struct{}, 4)
		}
		if _, dup := seen[digest]; dup {
			return
		}
		seen[digest] = struct{}{}
		digests = append(digests, digest)
	}
	appendOutput := func(output gjson.Result) {
		if !output.IsArray() {
			return
		}
		output.ForEach(func(_, item gjson.Result) bool {
			appendItem(item)
			return true
		})
	}

	rootType := strings.TrimSpace(root.Get("type").String())
	if openAIEncryptedLineageItemType(rootType) {
		appendItem(root)
		return digests
	}
	switch rootType {
	case "response.output_item.added", "response.output_item.done":
		appendItem(root.Get("item"))
	case "response.completed", "response.done", "response.incomplete":
		appendOutput(root.Get("response.output"))
		if len(digests) == 0 {
			appendOutput(root.Get("output"))
		}
	case "":
		// 非流式 Responses / /v1/responses/compact JSON（无顶层 type）或
		// 仅由 SSE event: 行指定类型的 data 帧。
		appendOutput(root.Get("output"))
		appendOutput(root.Get("response.output"))
		appendItem(root.Get("item"))
	}
	return digests
}

// recordOpenAIResponseEncryptedContentOwners 登记上游响应中新签发的密文摘要归属。
func (s *OpenAIGatewayService) recordOpenAIResponseEncryptedContentOwners(ctx context.Context, account *Account, payload []byte) {
	s.recordOpenAIResponseEncryptedContentOwnersDedup(ctx, account, payload, nil)
}

// recordOpenAIResponseEncryptedContentOwnersDedup 登记上游响应中新签发的密文摘要归属，
// 可选借助单流 seen 集合去重，避免 output_item.done 与 response.completed 重复写入。
func (s *OpenAIGatewayService) recordOpenAIResponseEncryptedContentOwnersDedup(
	ctx context.Context,
	account *Account,
	payload []byte,
	seen map[string]struct{},
) {
	if s == nil || len(payload) == 0 || !bytes.Contains(payload, openAIEncryptedContentKeyBytes) {
		return
	}
	ownerID := openAIEncryptedContentOwnerID(account)
	if ownerID <= 0 {
		return
	}
	digests := collectOpenAIResponseEncryptedContentDigestsRaw(payload)
	if len(digests) == 0 {
		return
	}
	if seen != nil {
		fresh := digests[:0]
		for _, digest := range digests {
			if _, dup := seen[digest]; dup {
				continue
			}
			seen[digest] = struct{}{}
			fresh = append(fresh, digest)
		}
		digests = fresh
		if len(digests) == 0 {
			return
		}
	}
	stateStore := s.getOpenAIWSStateStore()
	if stateStore == nil {
		return
	}
	stateStore.BindEncryptedContentOwners(ctx, digests, ownerID, s.openAIEncryptedContentOwnerTTL())
}

// openAIEncryptedContentOwnerRecorder 在单次流/回合生命周期内按需延迟初始化去重表，
// 零热路径分配地登记响应签发的 encrypted_content 归属。
type openAIEncryptedContentOwnerRecorder struct {
	svc     *OpenAIGatewayService
	account *Account
	seen    map[string]struct{}
}

func (r *openAIEncryptedContentOwnerRecorder) Observe(ctx context.Context, payload []byte) {
	if r == nil || r.svc == nil || len(payload) == 0 || !bytes.Contains(payload, openAIEncryptedContentKeyBytes) {
		return
	}
	if r.seen == nil {
		r.seen = make(map[string]struct{}, 4)
	}
	r.svc.recordOpenAIResponseEncryptedContentOwnersDedup(ctx, r.account, payload, r.seen)
}

func (r *openAIEncryptedContentOwnerRecorder) ObserveEvent(ctx context.Context, eventType string, payload []byte) {
	switch strings.TrimSpace(eventType) {
	case "response.output_item.added", "response.output_item.done", "response.completed", "response.done", "response.incomplete":
		r.Observe(ctx, payload)
	}
}

// Reset 清空单回合去重集合，供多回合长连接（如 WSv2 passthrough）在回合终态后重置，
// 防止 seen map 随连接生命周期单调增长。
func (r *openAIEncryptedContentOwnerRecorder) Reset() {
	if r == nil {
		return
	}
	r.seen = nil
}

func openAIForeignEncryptedContentDigests(digests []string, owners map[string]int64, targetOwnerID int64) map[string]struct{} {
	if len(digests) == 0 || len(owners) == 0 || targetOwnerID <= 0 {
		return nil
	}
	var foreign map[string]struct{}
	for _, digest := range digests {
		ownerID := owners[digest]
		// Fail-Open：ownerID == 0（未知/过期/Redis 故障）或 ownerID == targetOwnerID 均放行保留。
		if ownerID > 0 && ownerID != targetOwnerID {
			if foreign == nil {
				foreign = make(map[string]struct{}, len(owners))
			}
			foreign[digest] = struct{}{}
		}
	}
	return foreign
}

// stripForeignOpenAIEncryptedContentRaw 在请求发往 account 之前主动预剥离已知由其他
// OpenAI 账号签发的 encrypted_content 项，实现跨号零撞 400。
//
// 不变式：
//   - 不含 encrypted_content 的普通请求零 JSON 解析、零锁、零 Redis 访问；
//   - Fail-Open：未知/过期/同账号密文一律原样保留；
//   - 不可变：有改动时返回全新 payload 副本，绝不原地修改调用方 slice；
//   - 不拉黑：绝不写入会话级 invalid_encrypted_content 黑名单，以便回到原账号时可解密。
func (s *OpenAIGatewayService) stripForeignOpenAIEncryptedContentRaw(
	ctx context.Context,
	account *Account,
	payload []byte,
) ([]byte, int, error) {
	return s.stripForeignOpenAIEncryptedContentRawWithMetrics(ctx, account, payload, true)
}

func (s *OpenAIGatewayService) openAIHandoffCheckpointLookup(ctx context.Context, stateStore OpenAIWSStateStore) openAIHandoffCheckpointLookup {
	if s == nil || stateStore == nil {
		return nil
	}
	cfg := s.openAISessionContinuityConfig()
	if !cfg.Enabled || !cfg.HandoffCheckpointEnabled {
		return nil
	}
	return func(digest string) string {
		return stateStore.GetHandoffCheckpoint(ctx, digest)
	}
}

func (s *OpenAIGatewayService) stripForeignOpenAIEncryptedContentRawWithMetrics(
	ctx context.Context,
	account *Account,
	payload []byte,
	recordMetric bool,
) ([]byte, int, error) {
	strippedPayload, strippedCount, _, err := s.stripForeignOpenAIEncryptedContentRawDetailed(ctx, account, payload, recordMetric)
	return strippedPayload, strippedCount, err
}

func (s *OpenAIGatewayService) stripForeignOpenAIEncryptedContentRawDetailed(
	ctx context.Context,
	account *Account,
	payload []byte,
	recordMetric bool,
) ([]byte, int, int, error) {
	if s == nil || len(payload) == 0 || !bytes.Contains(payload, openAIEncryptedContentKeyBytes) {
		return payload, 0, 0, nil
	}
	targetOwnerID := openAIEncryptedContentOwnerID(account)
	if targetOwnerID <= 0 {
		return payload, 0, 0, nil
	}
	digests := collectOpenAIEncryptedContentDigestsRaw(payload)
	if len(digests) == 0 {
		return payload, 0, 0, nil
	}
	stateStore := s.getOpenAIWSStateStore()
	if stateStore == nil {
		return payload, 0, 0, nil
	}
	owners := stateStore.GetEncryptedContentOwners(ctx, digests)
	foreign := openAIForeignEncryptedContentDigests(digests, owners, targetOwnerID)
	if len(foreign) == 0 {
		return payload, 0, 0, nil
	}
	strippedPayload, strippedCount, injectedCount, err := stripOpenAIInvalidEncryptedContentRawWithHandoff(
		payload,
		foreign,
		s.openAIHandoffCheckpointLookup(ctx, stateStore),
	)
	if err != nil {
		return payload, 0, 0, err
	}
	if recordMetric {
		if strippedCount > 0 {
			s.RecordOpenAIProactiveEncryptedContentStrip(strippedCount)
		}
		if injectedCount > 0 {
			s.RecordOpenAIHandoffCheckpointInjected()
		}
	}
	return strippedPayload, strippedCount, injectedCount, nil
}

// stripForeignOpenAIEncryptedContentLogged 对 payload 执行跨账号密文主动预剥离并记观测日志；
// 剥离出错时按 fail-open 原样返回。
func (s *OpenAIGatewayService) stripForeignOpenAIEncryptedContentLogged(
	ctx context.Context,
	account *Account,
	payload []byte,
	logKey string,
	turn int,
) ([]byte, int) {
	return s.stripForeignOpenAIEncryptedContentLoggedWithMetrics(ctx, account, payload, logKey, turn, true)
}

func (s *OpenAIGatewayService) stripForeignOpenAIEncryptedContentLoggedWithMetrics(
	ctx context.Context,
	account *Account,
	payload []byte,
	logKey string,
	turn int,
	recordMetric bool,
) ([]byte, int) {
	strippedPayload, strippedCount, _ := s.stripForeignOpenAIEncryptedContentLoggedDetailed(ctx, account, payload, logKey, turn, recordMetric)
	return strippedPayload, strippedCount
}

func (s *OpenAIGatewayService) stripForeignOpenAIEncryptedContentLoggedDetailed(
	ctx context.Context,
	account *Account,
	payload []byte,
	logKey string,
	turn int,
	recordMetric bool,
) ([]byte, int, int) {
	strippedPayload, strippedCount, injectedCount, stripErr := s.stripForeignOpenAIEncryptedContentRawDetailed(ctx, account, payload, recordMetric)
	if stripErr != nil {
		accountID := int64(0)
		if account != nil {
			accountID = account.ID
		}
		logOpenAIWSModeInfo(
			"%s_skip account_id=%d turn=%d reason=strip_error cause=%s",
			logKey,
			accountID,
			turn,
			truncateOpenAIWSLogValue(stripErr.Error(), openAIWSLogValueMaxLen),
		)
		return payload, 0, 0
	}
	if strippedCount > 0 {
		accountID := int64(0)
		if account != nil {
			accountID = account.ID
		}
		logOpenAIWSModeInfo(
			"%s account_id=%d owner_id=%d turn=%d stripped_items=%d handoff_injected=%d",
			logKey,
			accountID,
			openAIEncryptedContentOwnerID(account),
			turn,
			strippedCount,
			injectedCount,
		)
	}
	return strippedPayload, strippedCount, injectedCount
}

// stripForeignOpenAIEncryptedContentFromReplayItems 对 WS replay 历史序列执行同款
// 跨账号密文主动预剥离，并计入 proactive strip 指标。
func (s *OpenAIGatewayService) stripForeignOpenAIEncryptedContentFromReplayItems(
	ctx context.Context,
	account *Account,
	items []json.RawMessage,
) ([]json.RawMessage, int) {
	return s.stripForeignOpenAIEncryptedContentFromReplayItemsWithMetrics(ctx, account, items, true)
}

func (s *OpenAIGatewayService) stripForeignOpenAIEncryptedContentFromReplayItemsWithMetrics(
	ctx context.Context,
	account *Account,
	items []json.RawMessage,
	recordMetric bool,
) ([]json.RawMessage, int) {
	next, strippedCount, _ := s.stripForeignOpenAIEncryptedContentFromReplayItemsDetailed(ctx, account, items, recordMetric)
	return next, strippedCount
}

func (s *OpenAIGatewayService) stripForeignOpenAIEncryptedContentFromReplayItemsDetailed(
	ctx context.Context,
	account *Account,
	items []json.RawMessage,
	recordMetric bool,
) ([]json.RawMessage, int, int) {
	if s == nil || len(items) == 0 {
		return items, 0, 0
	}
	targetOwnerID := openAIEncryptedContentOwnerID(account)
	if targetOwnerID <= 0 {
		return items, 0, 0
	}
	var digests []string
	var seen map[string]struct{}
	for _, item := range items {
		if len(item) == 0 || !bytes.Contains(item, openAIEncryptedContentKeyBytes) {
			continue
		}
		parsed := gjson.Parse(openAIWSPayloadStringView(item))
		if !parsed.IsObject() || !openAIEncryptedLineageItemType(parsed.Get("type").String()) {
			continue
		}
		encrypted := parsed.Get("encrypted_content")
		if encrypted.Type != gjson.String || encrypted.String() == "" {
			continue
		}
		digest := openAIEncryptedContentDigest(encrypted.String())
		if seen == nil {
			seen = make(map[string]struct{}, 4)
		}
		if _, dup := seen[digest]; dup {
			continue
		}
		seen[digest] = struct{}{}
		digests = append(digests, digest)
	}
	if len(digests) == 0 {
		return items, 0, 0
	}
	stateStore := s.getOpenAIWSStateStore()
	if stateStore == nil {
		return items, 0, 0
	}
	owners := stateStore.GetEncryptedContentOwners(ctx, digests)
	foreign := openAIForeignEncryptedContentDigests(digests, owners, targetOwnerID)
	if len(foreign) == 0 {
		return items, 0, 0
	}
	next, strippedCount, injectedCount := stripOpenAIInvalidEncryptedContentFromReplayItemsWithHandoff(
		items,
		foreign,
		s.openAIHandoffCheckpointLookup(ctx, stateStore),
	)
	if recordMetric {
		if strippedCount > 0 {
			s.RecordOpenAIProactiveEncryptedContentStrip(strippedCount)
		}
		if injectedCount > 0 {
			s.RecordOpenAIHandoffCheckpointInjected()
		}
	}
	return next, strippedCount, injectedCount
}

// stripForeignOpenAIEncryptedContentForWSTurn 在 WS 单回合内同时对当前帧 payload 与主 replay
// 序列执行跨账号密文主动预剥离，并可选同步清理 failover 镜像副本（镜像副本不计指标）。
// 合并当前帧与主 replay 序列的实际剥离项数后，仅记录一次 proactive strip 事件，避免同回合
// 既剥当前帧又剥 replay 时漏计 items 或重复计 event。
func (s *OpenAIGatewayService) stripForeignOpenAIEncryptedContentForWSTurn(
	ctx context.Context,
	account *Account,
	payload []byte,
	logKey string,
	turn int,
	replayItems []json.RawMessage,
	replayExists bool,
	failoverMirrorItems []json.RawMessage,
	failoverMirrorExists bool,
) ([]byte, []json.RawMessage, []json.RawMessage, int) {
	nextPayload := payload
	nextReplay := replayItems
	nextFailoverMirror := failoverMirrorItems

	strippedPayload, strippedCurrent, injectedCurrent := s.stripForeignOpenAIEncryptedContentLoggedDetailed(
		ctx, account, payload, logKey, turn, false,
	)
	if strippedCurrent > 0 {
		nextPayload = strippedPayload
	}
	strippedReplay := 0
	injectedReplay := 0
	if replayExists {
		nextReplay, strippedReplay, injectedReplay = s.stripForeignOpenAIEncryptedContentFromReplayItemsDetailed(
			ctx, account, replayItems, false,
		)
	}
	if failoverMirrorExists {
		nextFailoverMirror, _, _ = s.stripForeignOpenAIEncryptedContentFromReplayItemsDetailed(
			ctx, account, failoverMirrorItems, false,
		)
	}
	totalStripped := strippedCurrent + strippedReplay
	if totalStripped > 0 {
		s.RecordOpenAIProactiveEncryptedContentStrip(totalStripped)
	}
	if injectedCurrent+injectedReplay > 0 {
		s.RecordOpenAIHandoffCheckpointInjected()
	}
	return nextPayload, nextReplay, nextFailoverMirror, totalStripped
}
