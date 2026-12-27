//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type otokVideoBrokenBody struct{}

func (otokVideoBrokenBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
func (otokVideoBrokenBody) Close() error             { return nil }

func TestOtokVideoContentFailed(t *testing.T) {
	for _, tt := range []struct {
		status, enabled string
		bill            bool
	}{
		{`{"status":"done","video":{"duration":6,"url":"https://vidgen.x.ai/task"}}`, "1", true},
		{`{"status":"done","video":{"url":"https://vidgen.x.ai/task"}}`, "0", false},
		{`{"status":"pending","video":{"url":"https://vidgen.x.ai/task"}}`, "1", false},
		{`{"status":"done","request_id":"other","video":{"url":"https://vidgen.x.ai/task"}}`, "1", false},
	} {
		t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", tt.enabled)
		u := &grokMediaContentUpstreamStub{responses: []*http.Response{grokMediaContentStatusResponse(tt.status), {StatusCode: 200, Header: http.Header{}, Body: otokVideoBrokenBody{}}}}
		s := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: u}
		c, _ := grokMediaContentTestContext(http.MethodGet, "/v1/videos/task/content", nil)
		res, err := s.ForwardGrokMedia(t.Context(), c, grokMediaContentTestAccount(), GrokMediaEndpointVideoContent, "task", nil, "")
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		require.Len(t, u.requests, 2)
		if !tt.bill {
			require.Nil(t, res)
			continue
		}
		require.NotNil(t, res)
		require.Equal(t, 1, res.VideoCount)
		require.Equal(t, "task", res.ResponseID)
		require.Equal(t, 6, res.VideoDurationSeconds)
	}
}

func TestOtokVideoStatusPoll(t *testing.T) {
	for _, tt := range []struct {
		account        *Account
		id, status     string
		terminal       bool
		tokens, videos int
	}{
		{grokMediaContentTestAccount(), "task", `{"status":"done","video":{"duration":6,"url":"https://vidgen.x.ai/task"}}`, true, 0, 1},
		{grokMediaContentTestAccount(), "task", `{"status":"done","video":{}}`, false, 0, 0},
		{grokMediaContentTestAccount(), "task", `{"status":"expired"}`, true, 0, 0},
		{seedanceTestAccount(), "seedance:task", `{"status":"succeeded","id":"task","usage":{"completion_tokens":301}}`, true, 301, 0},
		{seedanceTestAccount(), "seedance:task", `{"status":"succeeded","id":"other","usage":{"completion_tokens":301}}`, false, 0, 0},
		{seedanceTestAccount(), "seedance:task", `{"status":"succeeded","id":"task","usage":{"completion_tokens":1.4}}`, false, 0, 0},
		{seedanceTestAccount(), "seedance:task", `{"status":"failed","id":"task","usage":{"completion_tokens":301}}`, true, 0, 0},
	} {
		u := &grokMediaContentUpstreamStub{response: grokMediaContentStatusResponse(tt.status)}
		s := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: u}
		res, terminal := s.OtokVideoPollCompletion(t.Context(), tt.account, tt.id)
		require.Equal(t, tt.terminal, terminal, tt.status)
		require.Len(t, u.requests, 1)
		require.Equal(t, http.MethodGet, u.request.Method)
		require.True(t, HTTPUpstreamRedirectsDisabled(u.request.Context()))
		if tt.tokens+tt.videos == 0 {
			require.Nil(t, res)
			continue
		}
		require.NotNil(t, res)
		require.Equal(t, tt.id, res.ResponseID)
		require.Equal(t, tt.tokens, res.Usage.OutputTokens)
		require.Equal(t, tt.videos, res.VideoCount)
	}
}

func TestOtokVideoSeedanceContext(t *testing.T) {
	t.Setenv("OTOK_DRAIN_ENABLED", "1")
	ctx, cancel := context.WithCancel(t.Context())
	create := otokVideoSeedanceContext(ctx, SeedanceEndpointCreate)
	status := otokVideoSeedanceContext(ctx, SeedanceEndpointStatus)
	remove := otokVideoSeedanceContext(ctx, SeedanceEndpointDelete)
	cancel()
	require.NoError(t, create.Err())
	require.NoError(t, status.Err())
	require.ErrorIs(t, remove.Err(), context.Canceled)
	require.ErrorIs(t, otokVideoSeedanceContext(ctx, SeedanceEndpointCreate).Err(), context.Canceled)
}
