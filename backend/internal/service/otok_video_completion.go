package service

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

func otokVideoSeedanceContext(ctx context.Context, endpoint GrokMediaEndpoint) context.Context {
	if endpoint == SeedanceEndpointCreate || endpoint == SeedanceEndpointStatus {
		return OtokBillableUpstreamContext(ctx)
	}
	return ctx
}

// 视频按任务完成结算一次。保留已验证的完成证据，同时原样返回下载错误。
func otokVideoPreserveCompletion(ctx context.Context, result **OpenAIForwardResult, err *error, body []byte, id string, start time.Time) {
	if *err == nil || !OtokPartialUsageEnabled(ctx) {
		return
	}
	if done := otokVideoConfirmedResult(body, id, false); done != nil {
		done.Duration = time.Since(start)
		*result = done
	}
}

func otokVideoConfirmedResult(body []byte, id string, seedance bool) *OpenAIForwardResult {
	if id == "" || !gjson.ValidBytes(body) || gjson.GetBytes(body, "error").Exists() {
		return nil
	}
	if seedance {
		if gjson.GetBytes(body, "status").String() != "succeeded" || SeedanceTaskKey(gjson.GetBytes(body, "id").String()) != id {
			return nil
		}
		tokens := gjson.GetBytes(body, "usage.completion_tokens")
		n, err := strconv.Atoi(tokens.Raw)
		if tokens.Type != gjson.Number || err != nil || n <= 0 {
			return nil
		}
		return &OpenAIForwardResult{ResponseID: id, UpstreamModel: gjson.GetBytes(body, "model").String(), Usage: OpenAIUsage{OutputTokens: n}}
	}
	if gjson.GetBytes(body, "video.url").Type != gjson.String {
		return nil
	}
	done := ExtractGrokVideoBillingFromStatusBody(body, nil, id)
	if done == nil || done.ResponseID != id {
		return nil
	}
	return done
}

// OtokVideoPollCompletion 只对已核实归属的原账号发送一次状态 GET，不跟随重定向、下载文件或重建任务。
// 返回的布尔值表示已收到明确终态（包括失败）；没有计量证据始终返回 nil。
func (s *OpenAIGatewayService) OtokVideoPollCompletion(ctx context.Context, account *Account, id string) (*OpenAIForwardResult, bool) {
	if account == nil || (account.ProxyID != nil && account.Proxy == nil) {
		return nil, false
	}
	seedance := strings.HasPrefix(id, "seedance:")
	var target string
	var err error
	if seedance {
		if !account.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilitySeedance) {
			return nil, false
		}
		base, baseErr := s.validateUpstreamBaseURL(account.GetCredential("base_url"))
		if baseErr != nil {
			return nil, false
		}
		target, err = buildSeedanceURL(base, SeedanceEndpointStatus, strings.TrimPrefix(id, "seedance:"))
	} else if account.Platform == PlatformGrok {
		target, err = buildGrokMediaURL(account, s.cfg, GrokMediaEndpointVideoStatus, id)
	}
	if err != nil || target == "" {
		return nil, false
	}
	token, _, err := s.GetAccessToken(ctx, account)
	if err != nil || token == "" {
		return nil, false
	}
	req, err := http.NewRequestWithContext(WithHTTPUpstreamRedirectsDisabled(ctx), http.MethodGet, target, nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if account.IsGrokOAuth() && isGrokCLIProxyTarget(target) {
		applyGrokCLIHeaders(req.Header)
	}
	account.ApplyHeaderOverrides(req.Context(), req.Header)
	proxy := ""
	if account.ProxyID != nil {
		proxy = account.Proxy.URL()
	}
	resp, err := s.httpUpstream.Do(req, proxy, account.ID, account.Concurrency)
	if err != nil {
		return nil, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	body, err := readUpstreamResponseBodyLimited(resp.Body, 1<<20)
	if err != nil || !gjson.ValidBytes(body) {
		return nil, false
	}
	switch gjson.GetBytes(body, "status").String() {
	case "failed", "expired", "cancelled":
		return nil, true
	}
	done := otokVideoConfirmedResult(body, id, seedance)
	return done, done != nil
}
