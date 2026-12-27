package handler

import (
	"context"
	"net/http"
	"strings"

	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// 复用原端点归一化逻辑，入口处同时冻结本次配置和并发槽位时限。
func OtokInboundEndpointMiddleware(slotMinutes int) gin.HandlerFunc {
	next := InboundEndpointMiddleware()
	return func(c *gin.Context) {
		defer otokWatchBilling(c, slotMinutes)()
		next(c)
	}
}

func otokWatchBilling(c *gin.Context, slotMinutes int) func() {
	if c.Request == nil || c.Request.URL == nil {
		return func() {}
	}
	endpoint := GetInboundEndpoint(c)
	path := c.Request.URL.Path
	if c.Request.Method != http.MethodPost && (c.Request.Method != http.MethodGet ||
		(endpoint != EndpointResponses && endpoint != EndpointVideos && endpoint != EndpointSeedanceTasks)) {
		return func() {}
	}
	switch endpoint {
	case EndpointResponses, EndpointResponsesCompact, EndpointMessages, EndpointChatCompletions, EndpointSystemOne, EndpointAlphaSearch, EndpointEmbeddings,
		EndpointVideos, EndpointVideosGenerations, EndpointVideosEdits, EndpointVideosExtensions, EndpointSeedanceTasks:
		if strings.HasSuffix(path, "/count_tokens") {
			return func() {}
		}
	case EndpointGeminiModels:
		if !strings.HasSuffix(path, ":generateContent") && !strings.HasSuffix(path, ":streamGenerateContent") {
			return func() {}
		}
	default:
		switch path {
		case "/chat/completions", "/embeddings", "/messages":
			endpoint = "/v1" + path
		case "/v1/web_search", "/v1/x_search", "/v1beta/interactions":
			endpoint = path
		default:
			return func() {}
		}
	}
	ctx, finish := service.OtokWatchBilling(c.Request.Context(), endpoint, slotMinutes)
	c.Request = c.Request.WithContext(ctx)
	return finish
}

func otokBindBillingAccount(c *gin.Context, accountID int64) {
	if c.Request == nil {
		return
	}
	var userID int64
	if key, ok := middleware2.GetAPIKeyFromContext(c); ok && key != nil {
		userID = key.UserID
	}
	service.OtokSelectAccount(c.Request.Context(), userID, accountID)
}

func otokSubmitMandatory(ctx context.Context, task service.UsageRecordTask, submit func(context.Context, service.UsageRecordTask)) bool {
	if !service.OtokMustRecord(ctx) {
		return false
	}
	submit(ctx, task)
	return true
}
