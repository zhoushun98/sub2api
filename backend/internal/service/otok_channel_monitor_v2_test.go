package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// 本站自己拦下的用户 / key 额度用完类 429 归为 quota_or_balance（默认被忽略）；
// 账号并发、排队、RPM 之类的 429 仍属渠道容量问题，保持 rate_or_capacity。
func TestOtokChannelMonitorV2ClientQuotaClassification(t *testing.T) {
	tests := []struct {
		name string
		in   ChannelMonitorV2ErrorInput
		want string
	}{
		{"key 总额度", ChannelMonitorV2ErrorInput{ErrorType: "api_error", ErrorOwner: "client", ErrorSource: "client_request", StatusCode: 429, Message: "API key 额度已用完"}, "quota_or_balance"},
		{"key 5 小时限额", ChannelMonitorV2ErrorInput{StatusCode: 429, Message: "api key 5小时限额已用完"}, "quota_or_balance"},
		{"key 日限额", ChannelMonitorV2ErrorInput{StatusCode: 429, Message: "api key 日限额已用完"}, "quota_or_balance"},
		{"key 7 天限额", ChannelMonitorV2ErrorInput{StatusCode: 429, Message: "api key 7天限额已用完"}, "quota_or_balance"},
		{"订阅日限额", ChannelMonitorV2ErrorInput{StatusCode: 429, Message: "daily usage limit exceeded"}, "quota_or_balance"},
		{"用户平台额度", ChannelMonitorV2ErrorInput{StatusCode: 429, Message: "Daily usage quota exhausted for this platform."}, "quota_or_balance"},
		{"账号并发打满", ChannelMonitorV2ErrorInput{StatusCode: 429, Message: "Concurrency limit exceeded for account, please retry later"}, "rate_or_capacity"},
		{"排队已满", ChannelMonitorV2ErrorInput{StatusCode: 429, Message: "Too many pending requests, please retry later"}, "rate_or_capacity"},
		{"用户 RPM", ChannelMonitorV2ErrorInput{StatusCode: 429, Message: "user requests-per-minute limit exceeded"}, "rate_or_capacity"},
		{"上游 429", ChannelMonitorV2ErrorInput{ErrorOwner: "provider", StatusCode: 429, UpstreamStatusCode: 429, Message: "Rate limit reached"}, "rate_or_capacity"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { require.Equal(t, tt.want, ClassifyChannelMonitorV2Error(tt.in)) })
	}
}

func TestOtokChannelMonitorV2ClientQuotaNeedlesReturnsCopy(t *testing.T) {
	needles := OtokChannelMonitorV2ClientQuotaNeedles()
	require.NotEmpty(t, needles)
	needles[0] = "mutated"
	require.NotEqual(t, "mutated", OtokChannelMonitorV2ClientQuotaNeedles()[0])
}
