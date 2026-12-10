package service

// otokChannelMonitorV2ClientQuotaNeedles 是本站自己拦下的「用户 / key 额度用完」类报错的关键词（小写）。
//
// 上游 ClassifyChannelMonitorV2Error 的 quota_or_balance 只认上游供应商的英文报错，
// 本站的这些报错（状态码 429）会落到后面的「429 → rate_or_capacity」，被当成渠道容量问题算进可用率：
// 一个用户的 key 额度用完后脚本不停重试，就能把整个分组的状态卡片打成「异常」。
// 命中后归为 quota_or_balance（渠道监控默认忽略的客户端侧类别）。
//
// 只收额度类：账号并发打满（Concurrency limit exceeded for account）、排队已满（Too many pending requests）、
// RPM 限制仍按渠道容量统计。改动关键词时同步 repository.otokChannelMonitorV2ClientQuotaCaseSQL（有单测校验）。
var otokChannelMonitorV2ClientQuotaNeedles = []string{
	"额度已用完",                 // api key 额度已用完
	"限额已用完",                 // api key 5小时 / 日 / 7天限额已用完
	"usage limit exceeded",  // 订阅 daily / weekly / monthly usage limit exceeded
	"usage quota exhausted", // 用户平台额度 Daily / Weekly / Monthly usage quota exhausted for this platform.
}

// otokChannelMonitorV2ClientQuota 判断已转小写的错误文本是否属于本站拦下的额度用完。
func otokChannelMonitorV2ClientQuota(text string) bool {
	return channelMonitorV2ContainsAny(text, otokChannelMonitorV2ClientQuotaNeedles...)
}

// OtokChannelMonitorV2ClientQuotaNeedles 返回关键词副本，供 repository 校验聚合 SQL 与这里一致。
func OtokChannelMonitorV2ClientQuotaNeedles() []string {
	return append([]string(nil), otokChannelMonitorV2ClientQuotaNeedles...)
}
