package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/tidwall/gjson"
)

const (
	openAIHandoffCheckpointMaxInFlight      = 4
	openAIHandoffCheckpointRequestTimeout   = 45 * time.Second
	openAIHandoffCheckpointMaxResponseBytes = int64(2 << 20) // 2 MiB
	openAIHandoffHardCeiling5h              = 0.95
	defaultOpenAIHandoffWarn7dThreshold     = 0.75
	openAIHandoffDefaultModel               = "gpt-5.4"
	openAIHandoffCheckpointOpenTag          = "<context-handoff-checkpoint>"
	openAIHandoffCheckpointCloseTag         = "</context-handoff-checkpoint>"
	openAIHandoffFailureCooldown            = 10 * time.Minute
	openAIHandoffFailureCooldownMaxEntries  = 1024
)

var (
	openAICompactionKeyBytes           = []byte("compaction")
	openAIHandoffCheckpointMarkerBytes = []byte("context-handoff-checkpoint")
	openAIHandoffCheckpointTagPattern  = regexp.MustCompile(`(?i)<\s*/?\s*context-handoff-checkpoint\b[^>]*>`)
)

func isOpenAICompactionItemType(itemType string) bool {
	switch strings.TrimSpace(itemType) {
	case "compaction", "compaction_summary":
		return true
	default:
		return false
	}
}

// payloadMayContainOpenAICompaction 是热路径零分配前置剪枝：
// 99.9% 不含 compaction 密文的普通请求/响应零 JSON 解析、零分配、零锁。
func payloadMayContainOpenAICompaction(payload []byte) bool {
	return len(payload) > 0 &&
		bytes.Contains(payload, openAICompactionKeyBytes) &&
		bytes.Contains(payload, openAIEncryptedContentKeyBytes)
}

func extractLatestCompactionFromArray(arr gjson.Result, digest *string, raw *string) {
	if !arr.IsArray() {
		return
	}
	arr.ForEach(func(_, item gjson.Result) bool {
		extractCompactionFromItem(item, digest, raw)
		return true
	})
}

func extractCompactionFromItem(item gjson.Result, digest *string, raw *string) {
	if !item.IsObject() {
		return
	}
	if !isOpenAICompactionItemType(item.Get("type").String()) {
		return
	}
	encrypted := item.Get("encrypted_content")
	if encrypted.Type != gjson.String || encrypted.String() == "" {
		return
	}
	*digest = openAIEncryptedContentDigest(encrypted.String())
	*raw = item.Raw
}

func extractLatestCompactionFromInputField(input gjson.Result, digest *string, raw *string) {
	if !input.Exists() {
		return
	}
	if input.IsArray() {
		extractLatestCompactionFromArray(input, digest, raw)
	} else if input.IsObject() {
		extractCompactionFromItem(input, digest, raw)
	}
}

// extractLatestOpenAICompactionItemRawFromResponse 仅从上游响应输出字段
// （直接 compaction 对象、SSE item、output[]、response.output[]）提取最新一条
// compaction 密文项并返回独立字节拷贝；严格不扫描 input，防止误把回显的旧他号密文
// 归属到当前账号。
func extractLatestOpenAICompactionItemRawFromResponse(payload []byte) (digest string, rawItem []byte, ok bool) {
	if !payloadMayContainOpenAICompaction(payload) {
		return "", nil, false
	}
	root := gjson.Parse(openAIWSPayloadStringView(payload))
	if !root.IsObject() {
		return "", nil, false
	}

	var latestDigest, latestRaw string
	rootType := strings.TrimSpace(root.Get("type").String())
	if isOpenAICompactionItemType(rootType) {
		extractCompactionFromItem(root, &latestDigest, &latestRaw)
	} else {
		switch rootType {
		case "response.output_item.added", "response.output_item.done":
			extractCompactionFromItem(root.Get("item"), &latestDigest, &latestRaw)
		case "response.completed", "response.done", "response.incomplete":
			extractLatestCompactionFromArray(root.Get("response.output"), &latestDigest, &latestRaw)
			if latestDigest == "" {
				extractLatestCompactionFromArray(root.Get("output"), &latestDigest, &latestRaw)
			}
		case "":
			extractLatestCompactionFromArray(root.Get("output"), &latestDigest, &latestRaw)
			extractLatestCompactionFromArray(root.Get("response.output"), &latestDigest, &latestRaw)
			extractCompactionFromItem(root.Get("item"), &latestDigest, &latestRaw)
		}
	}
	if latestDigest == "" || latestRaw == "" {
		return "", nil, false
	}
	return latestDigest, append([]byte(nil), latestRaw...), true
}

// extractLatestOpenAICompactionItemRawFromRequest 仅从请求 input[] / input /
// response.input 字段提取最新一条 compaction 密文项并返回独立字节拷贝。
func extractLatestOpenAICompactionItemRawFromRequest(payload []byte) (digest string, rawItem []byte, ok bool) {
	if !payloadMayContainOpenAICompaction(payload) {
		return "", nil, false
	}
	root := gjson.Parse(openAIWSPayloadStringView(payload))
	if !root.IsObject() {
		return "", nil, false
	}

	var latestDigest, latestRaw string
	extractLatestCompactionFromInputField(root.Get("input"), &latestDigest, &latestRaw)
	if latestDigest == "" {
		extractLatestCompactionFromInputField(root.Get("response.input"), &latestDigest, &latestRaw)
	}
	if latestDigest == "" || latestRaw == "" {
		return "", nil, false
	}
	return latestDigest, append([]byte(nil), latestRaw...), true
}

// extractLatestOpenAICompactionItemRaw 是纯提取器：严格只匹配
// type == "compaction" || type == "compaction_summary" 且含非空字符串 encrypted_content
// 的项（绝不把普通 reasoning 误判为 compaction），支持从请求 input[]/input 及响应
// output[]/response.output[]/item/直接对象中提取最新一条 compaction 项的 SHA-256 摘要
// 与独立拷贝的原始 JSON。
func extractLatestOpenAICompactionItemRaw(payload []byte) (digest string, rawItem []byte, ok bool) {
	if !payloadMayContainOpenAICompaction(payload) {
		return "", nil, false
	}
	if d, raw, found := extractLatestOpenAICompactionItemRawFromResponse(payload); found {
		return d, raw, true
	}
	return extractLatestOpenAICompactionItemRawFromRequest(payload)
}

// openAIHandoffCompactionObserver 在流式 SSE/WS 回合中零缓冲整流地轻量捕获
// 本轮最后一条上游产出的 compaction 项原始字节。
type openAIHandoffCompactionObserver struct {
	digest  string
	rawItem []byte
}

func (o *openAIHandoffCompactionObserver) ObserveEvent(eventType string, payload []byte) {
	if o == nil || !payloadMayContainOpenAICompaction(payload) {
		return
	}
	switch strings.TrimSpace(eventType) {
	case "response.output_item.added", "response.output_item.done", "response.completed", "response.done", "response.incomplete":
		if digest, raw, ok := extractLatestOpenAICompactionItemRawFromResponse(payload); ok {
			o.digest = digest
			o.rawItem = raw
		}
	}
}

// openAIHandoffWarn7dThreshold 计算账号的 7d 交班预警触发水位（位于 (0, 0.95) 内）。
// 若配置了有效 7d 硬暂停阈值 hardStop7d，则取 max(softDrain7d, hardStop7d - 0.10)
// （当 hardStop7d <= softDrain7d 时回退 hardStop7d - 0.10，避免 7d 预警被跳过）；
// 未配置硬暂停时回退 max(softDrain7d, 0.75)。返回值 <= 0 表示关闭 7d 预警。
func openAIHandoffWarn7dThreshold(ctx context.Context, account *Account, softDrain7d float64) float64 {
	validSoft7d := !math.IsNaN(softDrain7d) && !math.IsInf(softDrain7d, 0) && softDrain7d > 0 && softDrain7d < 1
	_, hardStop7d := resolveOpenAIQuotaAutoPauseThresholds(ctx, account)
	disabled7d := account != nil && resolveAccountExtraBool(account.Extra, "auto_pause_7d_disabled")

	var warn7d float64
	if !disabled7d && hardStop7d > 0 {
		warn7d = hardStop7d - 0.10
		if validSoft7d && hardStop7d > softDrain7d && softDrain7d > warn7d {
			warn7d = softDrain7d
		}
	} else if validSoft7d {
		warn7d = math.Max(softDrain7d, defaultOpenAIHandoffWarn7dThreshold)
	} else {
		warn7d = defaultOpenAIHandoffWarn7dThreshold
	}
	if warn7d <= 0 {
		warn7d = defaultOpenAIHandoffWarn7dThreshold
	}
	if warn7d >= openAIHandoffHardCeiling5h {
		return 0
	}
	return warn7d
}

// openAIQuotaInHandoffWarnBand 判断账号 A 的有效 5h 或 7d 利用率是否处于交班预警带
// （5h 处于 [warn5h, 0.95) 或 7d 处于 [warn7d, 0.95)，且两窗口均未触及 0.95 枯竭红线）。
// 保留 4 参数签名向后兼容，内部采用默认 7d 软排水阈值（0.70）。
func openAIQuotaInHandoffWarnBand(
	ctx context.Context,
	account *Account,
	warn5h float64,
	now time.Time,
) (inBand bool, util float64, hasSignal bool) {
	return openAIQuotaInHandoffWarnBandWith7d(ctx, account, warn5h, defaultOpenAISoftDrain7dThreshold, now)
}

// openAIQuotaInHandoffWarnBandWith7d 同时评估 5h 与 7d 两个窗口的交班预警带：
// 即使 A 刚在本轮冲过 65% (5h) 或 85% (7d) 硬暂停阈值，只要任一窗口落入对应预警带且
// 5h / 7d 均未 >= 0.95（仍有真实上游余量），即可立刻静默完成这 1 笔最后交班。
func openAIQuotaInHandoffWarnBandWith7d(
	ctx context.Context,
	account *Account,
	warn5h float64,
	softDrain7d float64,
	now time.Time,
) (inBand bool, util float64, hasSignal bool) {
	if account == nil || !account.IsOpenAIOAuthLike() || len(account.Extra) == 0 {
		return false, 0, false
	}
	if now.IsZero() {
		now = time.Now()
	}

	validWarn5h := !math.IsNaN(warn5h) && !math.IsInf(warn5h, 0) && warn5h > 0 && warn5h < openAIHandoffHardCeiling5h
	warn7d := openAIHandoffWarn7dThreshold(ctx, account, softDrain7d)
	validWarn7d := warn7d > 0 && warn7d < openAIHandoffHardCeiling5h
	if !validWarn5h && !validWarn7d {
		return false, 0, false
	}

	stale := openAICodexSnapshotStaleForPause(account.Extra, now)
	window5h, window7d := openAICanonicalQuotaWindows(account.Extra, now)

	var has5h, inBand5h bool
	var util5h float64
	if (!stale || openAIQuotaWindowResetPending(account.Extra, "5h", now)) && window5h.hasUsed && !window5h.reset {
		has5h = true
		util5h = clamp01(window5h.usedPercent / 100.0)
		if validWarn5h && util5h >= warn5h && util5h < openAIHandoffHardCeiling5h {
			inBand5h = true
		}
	}

	var has7d, inBand7d bool
	var util7d float64
	if (!stale || openAIQuotaWindowResetPending(account.Extra, "7d", now)) && window7d.hasUsed && !window7d.reset {
		has7d = true
		util7d = clamp01(window7d.usedPercent / 100.0)
		if validWarn7d && util7d >= warn7d && util7d < openAIHandoffHardCeiling5h {
			inBand7d = true
		}
	}

	if !has5h && !has7d {
		return false, 0, false
	}
	switch {
	case has5h && has7d:
		util = math.Max(util5h, util7d)
	case has5h:
		util = util5h
	default:
		util = util7d
	}
	// 任一有效窗口已触及或超过 95% 枯竭红线时禁止再发后台蒸馏请求。
	if (has5h && util5h >= openAIHandoffHardCeiling5h) || (has7d && util7d >= openAIHandoffHardCeiling5h) {
		return false, util, true
	}
	return inBand5h || inBand7d, util, true
}

func accountWithLatestCodexHeaders(account *Account, headers http.Header, now time.Time) *Account {
	if account == nil || headers == nil || account.IsShadow() {
		return account
	}
	if now.IsZero() {
		now = time.Now()
	}
	snapshot := ParseCodexRateLimitHeaders(headers)
	if snapshot == nil {
		return account
	}
	updates := buildCodexUsageExtraUpdates(snapshot, now)
	if len(updates) == 0 {
		return account
	}
	cloned := *account
	mergedExtra := make(map[string]any, len(account.Extra)+len(updates))
	for k, v := range account.Extra {
		mergedExtra[k] = v
	}
	for k, v := range updates {
		mergedExtra[k] = v
	}
	// 当响应头刷新了 5h/7d 利用率但未携带新的 reset_after_seconds 时，若既有
	// codex_{5h,7d}_reset_at 已过期（<= now），主动清理陈旧重置时间戳，避免误判为
	// window.reset == true 导致交班预警漏触发。
	for _, w := range [...]string{"5h", "7d"} {
		_, hasFreshUsed := updates["codex_"+w+"_used_percent"]
		_, hasFreshResetAt := updates["codex_"+w+"_reset_at"]
		_, hasFreshResetAfter := updates["codex_"+w+"_reset_after_seconds"]
		if hasFreshUsed && !hasFreshResetAt && !hasFreshResetAfter {
			resetKey := "codex_" + w + "_reset_at"
			if resetAtRaw, ok := mergedExtra[resetKey]; ok {
				if resetAt, err := parseTime(fmt.Sprint(resetAtRaw)); err == nil && !now.Before(resetAt) {
					delete(mergedExtra, resetKey)
				}
			}
		}
	}
	cloned.Extra = mergedExtra
	return &cloned
}

func (s *OpenAIGatewayService) isOpenAIHandoffDigestInFailureCooldown(digest string, now time.Time) bool {
	if s == nil || digest == "" {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	s.openaiHandoffFailedMu.RLock()
	until, ok := s.openaiHandoffFailedUntil[digest]
	s.openaiHandoffFailedMu.RUnlock()
	if !ok {
		return false
	}
	if now.Before(until) {
		return true
	}
	s.openaiHandoffFailedMu.Lock()
	if cur, exists := s.openaiHandoffFailedUntil[digest]; exists && !now.Before(cur) {
		delete(s.openaiHandoffFailedUntil, digest)
	}
	s.openaiHandoffFailedMu.Unlock()
	return false
}

func (s *OpenAIGatewayService) markOpenAIHandoffDigestFailed(digest string, now time.Time) {
	if s == nil || digest == "" {
		return
	}
	if now.IsZero() {
		now = time.Now()
	}
	s.openaiHandoffFailedMu.Lock()
	defer s.openaiHandoffFailedMu.Unlock()
	if s.openaiHandoffFailedUntil == nil {
		s.openaiHandoffFailedUntil = make(map[string]time.Time, 16)
	}
	if _, exists := s.openaiHandoffFailedUntil[digest]; !exists && len(s.openaiHandoffFailedUntil) >= openAIHandoffFailureCooldownMaxEntries {
		for k, exp := range s.openaiHandoffFailedUntil {
			if !now.Before(exp) {
				delete(s.openaiHandoffFailedUntil, k)
			}
		}
		if len(s.openaiHandoffFailedUntil) >= openAIHandoffFailureCooldownMaxEntries {
			var oldestKey string
			var oldestExp time.Time
			first := true
			for k, exp := range s.openaiHandoffFailedUntil {
				if first || exp.Before(oldestExp) {
					oldestKey = k
					oldestExp = exp
					first = false
				}
			}
			if !first {
				delete(s.openaiHandoffFailedUntil, oldestKey)
			}
		}
	}
	s.openaiHandoffFailedUntil[digest] = now.Add(openAIHandoffFailureCooldown)
}

func (s *OpenAIGatewayService) clearOpenAIHandoffDigestFailed(digest string) {
	if s == nil || digest == "" {
		return
	}
	s.openaiHandoffFailedMu.Lock()
	delete(s.openaiHandoffFailedUntil, digest)
	s.openaiHandoffFailedMu.Unlock()
}

func (s *OpenAIGatewayService) recordOpenAIHandoffCheckpointFailure(digest string) {
	if s == nil {
		return
	}
	s.markOpenAIHandoffDigestFailed(digest, time.Now())
	s.RecordOpenAIHandoffCheckpointFailed()
}

func (s *OpenAIGatewayService) handoffCheckpointSem() chan struct{} {
	s.openaiHandoffSemOnce.Do(func() {
		if s.openaiHandoffSem == nil {
			s.openaiHandoffSem = make(chan struct{}, openAIHandoffCheckpointMaxInFlight)
		}
	})
	return s.openaiHandoffSem
}

// waitOpenAIHandoffCheckpointJobsForTest 等待已派发的后台交班摘要任务及 Redis 异步落盘
// 全部完成，保证单元测试 100% 确定性。
func (s *OpenAIGatewayService) waitOpenAIHandoffCheckpointJobsForTest() {
	if s == nil {
		return
	}
	s.openaiHandoffWG.Wait()
	if store := s.getOpenAIWSStateStore(); store != nil {
		waitOpenAIWSStateStoreHandoffCheckpointPersistForTest(store)
	}
}

func (s *OpenAIGatewayService) maybeTriggerOpenAIHandoffCheckpointWithHeaders(
	ctx context.Context,
	account *Account,
	respHeaders http.Header,
	requestBody []byte,
	responsePayload []byte,
	model string,
	accessToken string,
) {
	if s == nil {
		return
	}
	cfg := s.openAISessionContinuityConfig()
	if !cfg.Enabled || !cfg.HandoffCheckpointEnabled {
		return
	}
	if !payloadMayContainOpenAICompaction(responsePayload) && !payloadMayContainOpenAICompaction(requestBody) {
		return
	}
	effectiveAccount := accountWithLatestCodexHeaders(account, respHeaders, time.Now())
	s.maybeTriggerOpenAIHandoffCheckpoint(ctx, effectiveAccount, requestBody, responsePayload, model, accessToken)
}

// maybeTriggerOpenAIHandoffCheckpoint 按严格 6 重门控决定是否为当前账号 A 派发一笔
// 静默后台交班摘要生成任务；不阻塞热路径、不修改账号健康分、不解密他号 compaction 密文。
func (s *OpenAIGatewayService) maybeTriggerOpenAIHandoffCheckpoint(
	ctx context.Context,
	account *Account,
	requestBody []byte,
	responsePayload []byte,
	model string,
	accessToken string,
) {
	if s == nil {
		return
	}
	// Gate 1: 主开关与交班摘要 opt-in 开关必须同时打开。
	cfg := s.openAISessionContinuityConfig()
	if !cfg.Enabled || !cfg.HandoffCheckpointEnabled {
		return
	}
	// 零热路径开销前置剪枝：不含 compaction 密文直接返回。
	if !payloadMayContainOpenAICompaction(responsePayload) && !payloadMayContainOpenAICompaction(requestBody) {
		return
	}
	// Gate 2: 必须是有效的 OpenAI OAuth-like 账号、具备非空 accessToken 且上游客户端可用。
	token := strings.TrimSpace(accessToken)
	if account == nil || !account.IsOpenAIOAuthLike() || account.ID <= 0 || token == "" || s.httpUpstream == nil {
		return
	}
	// Gate 3: 账号 A 有效 5h 或 7d 利用率须处于交班预警带（且两窗口均未 >= 0.95）。
	if openAIQuotaAutoPauseSettingsFromContext(ctx) == (OpsOpenAIAccountQuotaAutoPauseSettings{}) && s.settingService != nil {
		ctx = s.withOpenAIQuotaAutoPauseContext(ctx)
	}
	now := time.Now()
	warn5h := openAIHandoffWarn5hThreshold(cfg)
	if inBand, _, _ := openAIQuotaInHandoffWarnBandWith7d(ctx, account, warn5h, cfg.SoftDrain7dThreshold, now); !inBand {
		return
	}
	// Gate 4: 提取最新 compaction 项；响应刚产出的天然归属 A，否则从请求体提取并校验归属 == A。
	stateStore := s.getOpenAIWSStateStore()
	if stateStore == nil {
		return
	}
	digest, rawItem, ok := extractLatestOpenAICompactionItemRawFromResponse(responsePayload)
	if !ok {
		digest, rawItem, ok = extractLatestOpenAICompactionItemRawFromRequest(requestBody)
		if !ok {
			return
		}
		ownerID := openAIEncryptedContentOwnerID(account)
		if ownerID <= 0 {
			return
		}
		owners := stateStore.GetEncryptedContentOwners(ctx, []string{digest})
		if owners[digest] != ownerID {
			return
		}
	}
	// Gate 5: 命中失败冷却退避或已缓存则直接跳过，避免反复消耗高水位账号余量。
	if s.isOpenAIHandoffDigestInFailureCooldown(digest, now) {
		return
	}
	if stateStore.GetHandoffCheckpoint(ctx, digest) != "" {
		return
	}
	// Gate 6: 单飞去重 + 4 槽位有界非阻塞信号量；满载优雅丢弃，绝不阻塞主流程。
	if _, loaded := s.openaiHandoffInFlight.LoadOrStore(digest, struct{}{}); loaded {
		return
	}
	sem := s.handoffCheckpointSem()
	select {
	case sem <- struct{}{}:
		s.openaiHandoffWG.Add(1)
		go s.runOpenAIHandoffCheckpointJob(sem, stateStore, account, digest, rawItem, model, token, cfg)
	default:
		s.openaiHandoffInFlight.Delete(digest)
	}
}

type openAIHandoffCheckpointRequestBody struct {
	Model        string            `json:"model"`
	Store        bool              `json:"store"`
	Stream       bool              `json:"stream"`
	Instructions string            `json:"instructions"`
	Input        []json.RawMessage `json:"input"`
}

func buildOpenAIHandoffCheckpointRequestBody(
	account *Account,
	model string,
	compactionRaw []byte,
	maxTokens int,
) ([]byte, error) {
	handoffModel := strings.TrimSpace(model)
	if handoffModel != "" {
		handoffModel = normalizeOpenAIModelForUpstream(account, handoffModel)
	}
	if handoffModel == "" {
		handoffModel = openAIHandoffDefaultModel
	}
	if maxTokens < 128 || maxTokens > 4096 {
		maxTokens = defaultOpenAIHandoffSummaryMaxTokens
	}
	prompt := fmt.Sprintf(
		"Distill the compacted conversation context above into a concise, factual, dense plain-text engineering handoff checkpoint (target <= %d tokens). Avoid boilerplate and include only: 1) Primary goal and scope; 2) Modified files, key symbols, and confirmed technical decisions; 3) Active constraints and caveats; 4) Current progress and exact next step. Output plain text only.",
		maxTokens,
	)
	userMsg, err := marshalOpenAIUpstreamJSON(map[string]any{
		"type": "message",
		"role": "user",
		"content": []any{
			map[string]any{
				"type": "input_text",
				"text": prompt,
			},
		},
	})
	if err != nil {
		return nil, err
	}
	reqPayload := openAIHandoffCheckpointRequestBody{
		Model:        handoffModel,
		Store:        false,
		Stream:       true,
		Instructions: defaultCodexSynthInstructions(handoffModel),
		Input: []json.RawMessage{
			json.RawMessage(compactionRaw),
			json.RawMessage(userMsg),
		},
	}
	return marshalOpenAIUpstreamJSON(reqPayload)
}

// applyOpenAIHandoffCheckpointCodexHeaders 为后台交班蒸馏请求补齐与官方 Codex CLI
// 推理请求一致的完整会话头（session-id / thread-id / x-client-request-id /
// x-codex-window-id / x-codex-turn-metadata），基于 credAccount + digest 正交派生
// 合法 RFC 9562 UUIDv7，按官方 Rust serde 字段序序列化元数据，零网关品牌痕迹。
func applyOpenAIHandoffCheckpointCodexHeaders(headers http.Header, credAccount *Account, digest string, now time.Time) {
	if headers == nil {
		return
	}
	if now.IsZero() {
		now = time.Now()
	}
	nowMs := now.UnixMilli()

	acctScope := codexAccountIdentityNamespace(credAccount)
	if acctScope == "" && credAccount != nil && credAccount.ID > 0 {
		acctScope = fmt.Sprintf("acct:%d", credAccount.ID)
	}
	if acctScope == "" {
		acctScope = "anon"
	}

	var sessionID, threadID, installationID string
	if credAccount != nil {
		if seed, ok := codexFingerprintSeed(credAccount.Extra); ok {
			installationID = resolveConvergedInstallationID(credAccount, seed)
			switch credAccount.GetCodexFingerprintMode() {
			case codexFingerprintSession:
				sessionID = resolveConvergedSessionID(credAccount, seed)
				threadID = resolveConvergedThreadID(credAccount, seed, "handoff:"+digest)
			case codexFingerprintFull:
				sessionID = resolveConvergedSessionID(credAccount, seed)
				threadID = sessionID
			}
		} else if deviceID := credAccount.GetOpenAIDeviceID(); deviceID != "" {
			installationID = deviceID
		}
	}
	if threadID == "" {
		threadID = deriveStableCodexUUIDv7("codex-handoff:v1:thread:"+acctScope+":"+digest, nowMs)
	}
	if sessionID == "" {
		sessionID = threadID
	}
	turnID := deriveStableCodexUUIDv7("codex-handoff:v1:turn:"+acctScope+":"+digest, nowMs)
	windowID := threadID + ":0"

	headers.Set("session-id", sessionID)
	headers.Set("thread-id", threadID)
	headers.Set("x-client-request-id", threadID)
	headers.Set("x-codex-window-id", windowID)

	turnMetadata := map[string]any{
		"session_id":              sessionID,
		"thread_id":               threadID,
		"turn_id":                 turnID,
		"window_id":               windowID,
		"turn_started_at_unix_ms": nowMs,
	}
	if installationID != "" {
		turnMetadata["installation_id"] = installationID
	}
	if rawMeta, err := marshalCodexTurnMetadata(turnMetadata); err == nil && len(rawMeta) > 0 {
		headers.Set(openAIWSTurnMetadataHeader, string(rawMeta))
	}

	projectCodexOutboundHeaders(headers, false)
}

func (s *OpenAIGatewayService) runOpenAIHandoffCheckpointJob(
	sem chan struct{},
	stateStore OpenAIWSStateStore,
	account *Account,
	digest string,
	compactionRaw []byte,
	model string,
	accessToken string,
	cfg config.GatewayOpenAISessionContinuityConfig,
) {
	defer func() {
		<-sem
		s.openaiHandoffInFlight.Delete(digest)
		s.openaiHandoffWG.Done()
	}()

	bgCtx, cancel := context.WithTimeout(context.Background(), openAIHandoffCheckpointRequestTimeout)
	defer cancel()

	// 多副本分布式单飞锁：Redis NX 锁（60s TTL，500ms 超时封顶）避免多副本并发为同一
	// compactionDigest 重复发起后台请求；Redis 不可用或出错时 Fail-Open 回退本机单飞锁。
	if !stateStore.TryClaimHandoffCheckpointGeneration(bgCtx, digest, openAIHandoffCheckpointLockDefaultTTL) {
		return
	}

	// 1. 先解析凭据主体（Spark 影子账号须先解析母号，缺失或解析失败一律 Fail-Closed），
	//    确保后续代理校验、Rust TLS Bridge 池隔离与官方 Codex 身份头全程对齐母号。
	credAccount := account
	if account.IsShadow() {
		if s.accountRepo == nil || account.ParentAccountID == nil || *account.ParentAccountID <= 0 {
			s.recordOpenAIHandoffCheckpointFailure(digest)
			return
		}
		resolved, resolveErr := resolveCredentialAccount(bgCtx, s.accountRepo, account)
		if resolveErr != nil || resolved == nil {
			s.recordOpenAIHandoffCheckpointFailure(digest)
			return
		}
		credAccount = resolved
	}

	// 2. 代理 100% Fail-Closed：
	//    - Spark 影子自身无有效 ProxyID（且未单独要求初始代理）时，继承母号代理并按母号 Fail-Closed 校验；
	//    - 影子显式绑定自身 ProxyID 时，按影子自身代理 Fail-Closed 校验；
	//    - 凡绑定代理失效、缺失或解析失败一律中止，严禁直连宿主机 IP。
	proxyAccount := account
	if account.IsShadow() && account.ProxyID == nil && !account.RequireInitialProxy() {
		proxyAccount = credAccount
	}
	proxyURL, proxyErr := resolveAccountBoundProxyURL(bgCtx, proxyAccount, s.proxyRepo)
	if proxyErr != nil || proxyURL == blockedInitialProxyURL {
		s.recordOpenAIHandoffCheckpointFailure(digest)
		return
	}

	reqPayload, err := buildOpenAIHandoffCheckpointRequestBody(account, model, compactionRaw, openAIHandoffSummaryMaxTokens(cfg))
	if err != nil {
		s.recordOpenAIHandoffCheckpointFailure(digest)
		return
	}

	targetURL := strings.TrimSpace(s.openaiHandoffUpstreamURL)
	if targetURL == "" {
		targetURL = chatgptCodexURL
	}

	reqCtx := WithHTTPUpstreamProfile(bgCtx, HTTPUpstreamProfileOpenAI)
	reqCtx = withOpenAIBridgeAccountID(reqCtx, credAccount)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, targetURL, bytes.NewReader(reqPayload))
	if err != nil {
		s.recordOpenAIHandoffCheckpointFailure(digest)
		return
	}
	if targetURL == chatgptCodexURL {
		req.Host = "chatgpt.com"
	}

	identity := ResolveAccountCodexIdentity(credAccount)
	req.Header.Set("User-Agent", identity.userAgent)
	req.Header.Set("Originator", identity.originator)
	req.Header.Set("Version", identity.version)
	req.Header.Set("Authorization", "Bearer "+accessToken)
	setOpenAIChatGPTAccountHeaders(req.Header, credAccount)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	applyOpenAIHandoffCheckpointCodexHeaders(req.Header, credAccount, digest, time.Now())

	concurrency := credAccount.Concurrency
	if concurrency <= 0 {
		concurrency = account.Concurrency
	}
	resp, err := s.httpUpstream.Do(req, proxyURL, openAICredentialBridgeAccountID(credAccount), concurrency)
	if err != nil {
		// 后台交班失败严禁扣分或暂停账号 A，仅记失败计数并进入有界冷却。
		s.recordOpenAIHandoffCheckpointFailure(digest)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		s.recordOpenAIHandoffCheckpointFailure(digest)
		return
	}

	summary := extractOpenAIHandoffSummaryFromHTTPResponse(resp)
	summary = strings.TrimSpace(truncateOpenAIUTF8Bytes(summary, openAIHandoffCheckpointMaxBytes))
	if summary == "" {
		s.recordOpenAIHandoffCheckpointFailure(digest)
		return
	}

	s.clearOpenAIHandoffDigestFailed(digest)
	stateStore.BindHandoffCheckpoint(bgCtx, digest, summary, openAIHandoffCacheTTL(cfg))
	s.RecordOpenAIHandoffCheckpointGenerated()
}

type openAILimitedCountingReader struct {
	r     io.Reader
	limit int64
	n     int64
}

func (c *openAILimitedCountingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func (c *openAILimitedCountingReader) truncated() bool {
	return c.n > c.limit
}

func isOpenAIFailedOrIncompleteStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "failed", "incomplete", "cancelled", "canceled":
		return true
	default:
		return false
	}
}

func isOpenAISSEFailureEventType(eventType string) bool {
	switch strings.TrimSpace(eventType) {
	case "response.failed", "error", "response.incomplete", "response.cancelled", "response.canceled":
		return true
	default:
		return false
	}
}

func gjsonResultHasNonEmptyError(errVal gjson.Result) bool {
	if !errVal.Exists() || errVal.Type == gjson.Null || errVal.Type == gjson.False {
		return false
	}
	switch errVal.Type {
	case gjson.String:
		return strings.TrimSpace(errVal.String()) != ""
	case gjson.Number:
		return errVal.Float() != 0
	case gjson.True:
		return true
	case gjson.JSON:
		if errVal.IsObject() {
			hasKey := false
			errVal.ForEach(func(_, _ gjson.Result) bool {
				hasKey = true
				return false
			})
			return hasKey
		}
		if errVal.IsArray() {
			return len(errVal.Array()) > 0
		}
		return strings.TrimSpace(errVal.Raw) != ""
	default:
		return false
	}
}

func openAIResponseRootHasFailure(root gjson.Result) bool {
	if !root.IsObject() {
		return false
	}
	if isOpenAISSEFailureEventType(root.Get("type").String()) {
		return true
	}
	if gjsonResultHasNonEmptyError(root.Get("error")) || gjsonResultHasNonEmptyError(root.Get("response.error")) {
		return true
	}
	if isOpenAIFailedOrIncompleteStatus(root.Get("status").String()) ||
		isOpenAIFailedOrIncompleteStatus(root.Get("response.status").String()) {
		return true
	}
	return false
}

func extractOpenAIHandoffSummaryFromHTTPResponse(resp *http.Response) string {
	if resp == nil || resp.Body == nil {
		return ""
	}
	if isEventStreamResponse(resp.Header) {
		return extractOpenAIHandoffSummaryFromSSE(resp.Body)
	}
	limited := io.LimitReader(resp.Body, openAIHandoffCheckpointMaxResponseBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil || len(raw) == 0 || int64(len(raw)) > openAIHandoffCheckpointMaxResponseBytes {
		return ""
	}
	if bodyHasSSEFraming(raw) {
		return extractOpenAIHandoffSummaryFromSSE(bytes.NewReader(raw))
	}
	return extractOpenAIResponseOutputText(raw)
}

func extractOpenAIHandoffSummaryFromSSE(r io.Reader) string {
	if r == nil {
		return ""
	}
	cr := &openAILimitedCountingReader{
		r:     io.LimitReader(r, openAIHandoffCheckpointMaxResponseBytes+1),
		limit: openAIHandoffCheckpointMaxResponseBytes,
	}
	scanner := bufio.NewScanner(cr)
	buf := make([]byte, 0, 16*1024)
	scanner.Buffer(buf, 1<<20)

	var deltaBuilder strings.Builder
	var doneFallback string
	var completedFallback string
	pendingEventType := ""
	sawFailed := false
	sawCompleted := false
	const maxCollectBytes = openAIHandoffCheckpointMaxBytes + 256

	for scanner.Scan() {
		line := scanner.Text()
		if ev, ok := extractOpenAISSEEventLine(line); ok {
			pendingEventType = ev
			if isOpenAISSEFailureEventType(ev) {
				sawFailed = true
				break
			}
			continue
		}
		if strings.TrimSpace(line) == "" {
			pendingEventType = ""
			continue
		}
		data, ok := extractOpenAISSEDataLine(line)
		if !ok {
			continue
		}
		trimmed := strings.TrimSpace(data)
		if trimmed == "" {
			continue
		}
		if trimmed == "[DONE]" {
			if !sawFailed {
				sawCompleted = true
			}
			continue
		}
		dataBytes := []byte(trimmed)
		eventType := effectiveOpenAISSEEventType(dataBytes, pendingEventType)
		if isOpenAISSEFailureEventType(eventType) {
			sawFailed = true
			break
		}
		root := gjson.Parse(openAIWSPayloadStringView(dataBytes))
		if openAIResponseRootHasFailure(root) {
			sawFailed = true
			break
		}
		switch eventType {
		case "response.output_text.delta":
			if deltaBuilder.Len() < maxCollectBytes {
				if delta := root.Get("delta").String(); delta != "" {
					deltaBuilder.WriteString(delta)
				}
			}
		case "response.output_text.done":
			if deltaBuilder.Len() == 0 && doneFallback == "" {
				if text := strings.TrimSpace(root.Get("text").String()); text != "" {
					doneFallback = text
				}
			}
		case "response.completed", "response.done":
			sawCompleted = true
			if deltaBuilder.Len() == 0 && completedFallback == "" {
				if text := strings.TrimSpace(extractOpenAIResponseOutputText(dataBytes)); text != "" {
					completedFallback = text
				}
			}
		}
	}
	if sawFailed || scanner.Err() != nil || cr.truncated() || !sawCompleted {
		return ""
	}
	if s := strings.TrimSpace(deltaBuilder.String()); s != "" {
		return s
	}
	if doneFallback != "" {
		return doneFallback
	}
	return completedFallback
}

func extractOpenAIResponseOutputText(payload []byte) string {
	if len(payload) == 0 {
		return ""
	}
	root := gjson.Parse(openAIWSPayloadStringView(payload))
	if !root.IsObject() || openAIResponseRootHasFailure(root) {
		return ""
	}
	output := root.Get("response.output")
	if !output.IsArray() {
		output = root.Get("output")
	}
	var b strings.Builder
	const maxCollectBytes = openAIHandoffCheckpointMaxBytes + 256
	if output.IsArray() {
		output.ForEach(func(_, item gjson.Result) bool {
			if b.Len() >= maxCollectBytes {
				return false
			}
			content := item.Get("content")
			if content.IsArray() {
				content.ForEach(func(_, block gjson.Result) bool {
					if b.Len() >= maxCollectBytes {
						return false
					}
					blockType := strings.TrimSpace(block.Get("type").String())
					if blockType != "" && blockType != "output_text" && blockType != "text" {
						return true
					}
					if text := block.Get("text").String(); text != "" {
						if b.Len() > 0 {
							b.WriteByte('\n')
						}
						b.WriteString(text)
					}
					return true
				})
			} else if content.Type == gjson.String && content.String() != "" {
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(content.String())
			}
			return true
		})
	}
	if s := strings.TrimSpace(b.String()); s != "" {
		return s
	}
	if outText := strings.TrimSpace(root.Get("output_text").String()); outText != "" {
		return outText
	}
	return strings.TrimSpace(root.Get("response.output_text").String())
}

func truncateOpenAIHandoffEscapedUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := len(truncateOpenAIUTF8Bytes(s, maxBytes))
	// 若截断点恰好落在 &lt; 或 &gt; 实体中间，回退到 '&' 之前，避免截出残缺实体。
	start := cut - 3
	if start < 0 {
		start = 0
	}
	for i := start; i < cut; i++ {
		if s[i] == '&' && i+4 <= len(s) {
			entity := s[i : i+4]
			if entity == "&lt;" || entity == "&gt;" {
				cut = i
				break
			}
		}
	}
	return s[:cut]
}

func formatOpenAIHandoffCheckpointText(summary string) string {
	cleaned := strings.TrimSpace(summary)
	if cleaned == "" {
		return ""
	}
	// 中和摘要内部任意大小写变体的 <context-handoff-checkpoint...> / </context-handoff-checkpoint...> 标签，
	// 防止恶意或模型输出中的闭合标签在 role:"developer" 消息内提前关闭外层边界实现上下文越狱。
	cleaned = openAIHandoffCheckpointTagPattern.ReplaceAllStringFunc(cleaned, func(match string) string {
		match = strings.ReplaceAll(match, "<", "&lt;")
		match = strings.ReplaceAll(match, ">", "&gt;")
		return match
	})
	cleaned = strings.TrimSpace(truncateOpenAIHandoffEscapedUTF8Bytes(strings.TrimSpace(cleaned), openAIHandoffCheckpointMaxBytes))
	if cleaned == "" {
		return ""
	}
	return openAIHandoffCheckpointOpenTag + "\n" + cleaned + "\n" + openAIHandoffCheckpointCloseTag
}

func buildOpenAIHandoffCheckpointDeveloperMessage(checkpointText string) map[string]any {
	return map[string]any{
		"type": "message",
		"role": "developer",
		"content": []any{
			map[string]any{
				"type": "input_text",
				"text": checkpointText,
			},
		},
	}
}

func inputItemContainsHandoffCheckpoint(item any, checkpointText string) bool {
	if checkpointText == "" {
		return false
	}
	m, ok := item.(map[string]any)
	if !ok {
		return false
	}
	switch content := m["content"].(type) {
	case string:
		return strings.Contains(content, checkpointText)
	case []any:
		for _, block := range content {
			bm, ok := block.(map[string]any)
			if !ok {
				continue
			}
			if text, ok := bm["text"].(string); ok && strings.Contains(text, checkpointText) {
				return true
			}
		}
	}
	if text, ok := m["text"].(string); ok && strings.Contains(text, checkpointText) {
		return true
	}
	return false
}

func inputItemsContainHandoffCheckpoint(items []any, checkpointText string) bool {
	if checkpointText == "" || len(items) == 0 {
		return false
	}
	for _, item := range items {
		if inputItemContainsHandoffCheckpoint(item, checkpointText) {
			return true
		}
	}
	return false
}

func replayItemsContainHandoffCheckpoint(items []json.RawMessage, checkpointText string) bool {
	if checkpointText == "" || len(items) == 0 {
		return false
	}
	for _, item := range items {
		if len(item) == 0 || !bytes.Contains(item, openAIHandoffCheckpointMarkerBytes) {
			continue
		}
		parsed := gjson.Parse(openAIWSPayloadStringView(item))
		if !parsed.IsObject() {
			continue
		}
		content := parsed.Get("content")
		if content.Type == gjson.String && strings.Contains(content.String(), checkpointText) {
			return true
		}
		if content.IsArray() {
			matched := false
			content.ForEach(func(_, block gjson.Result) bool {
				if strings.Contains(block.Get("text").String(), checkpointText) {
					matched = true
					return false
				}
				return true
			})
			if matched {
				return true
			}
		}
		if text := parsed.Get("text"); text.Type == gjson.String && strings.Contains(text.String(), checkpointText) {
			return true
		}
	}
	return false
}
