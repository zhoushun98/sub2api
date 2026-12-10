//go:build integration

package repository

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func TestOtokChannelMonitorV2ConfigDropsDeletedGroups(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := &channelMonitorV2Repository{db: integrationDB}
	suffix := time.Now().UnixNano()

	live, err := client.Group.Create().SetName(fmt.Sprintf("otok-monitor-live-%d", suffix)).SetPlatform(service.PlatformGemini).Save(ctx)
	require.NoError(t, err)
	deleted, err := client.Group.Create().SetName(fmt.Sprintf("otok-monitor-deleted-%d", suffix)).SetPlatform(service.PlatformGemini).Save(ctx)
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(ctx, `UPDATE groups SET deleted_at = NOW() WHERE id = $1`, deleted.ID)
	require.NoError(t, err)

	var originalIDs []int64
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT group_ids FROM channel_monitor_v2_config WHERE id = 1`).Scan(pq.Array(&originalIDs)))
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(ctx, `UPDATE channel_monitor_v2_config SET group_ids = $1 WHERE id = 1`, pq.Array(originalIDs))
		_, _ = integrationDB.ExecContext(ctx, `DELETE FROM groups WHERE id = ANY($1)`, pq.Array([]int64{live.ID, deleted.ID}))
	})

	// 读：库里残留的已删除分组不出现在配置里。
	_, err = integrationDB.ExecContext(ctx, `UPDATE channel_monitor_v2_config SET group_ids = $1 WHERE id = 1`, pq.Array([]int64{live.ID, deleted.ID}))
	require.NoError(t, err)
	cfg, err := repo.GetConfig(ctx)
	require.NoError(t, err)
	require.Equal(t, []int64{live.ID}, cfg.GroupIDs)

	// 写：旧表单带着已删除分组保存，也不会写回库里。
	cfg.GroupIDs = []int64{live.ID, deleted.ID}
	updated, err := repo.UpdateConfig(ctx, *cfg, cfg.Version)
	require.NoError(t, err)
	require.Equal(t, []int64{live.ID}, updated.GroupIDs)
	var stored []int64
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT group_ids FROM channel_monitor_v2_config WHERE id = 1`).Scan(pq.Array(&stored)))
	require.Equal(t, []int64{live.ID}, stored)

	// 只勾了已删除分组时保留原值，不能变成空列表（= 全部分组）。
	_, err = integrationDB.ExecContext(ctx, `UPDATE channel_monitor_v2_config SET group_ids = $1 WHERE id = 1`, pq.Array([]int64{deleted.ID}))
	require.NoError(t, err)
	cfg, err = repo.GetConfig(ctx)
	require.NoError(t, err)
	require.Equal(t, []int64{deleted.ID}, cfg.GroupIDs)
}

// 本站拦下的 key 额度用完（429）聚合成 quota_or_balance；账号并发打满的 429 仍是 rate_or_capacity。
func TestOtokChannelMonitorV2AggregatesClientQuotaAsQuotaOrBalance(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := &channelMonitorV2Repository{db: integrationDB}
	suffix := time.Now().UnixNano()

	group, err := client.Group.Create().SetName(fmt.Sprintf("otok-monitor-quota-%d", suffix)).SetPlatform(service.PlatformOpenAI).Save(ctx)
	require.NoError(t, err)
	bucket := time.Now().UTC().Truncate(time.Minute).Add(-3 * time.Hour)
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(ctx, `DELETE FROM ops_error_logs WHERE group_id = $1`, group.ID)
		_, _ = integrationDB.ExecContext(ctx, `DELETE FROM channel_monitor_v2_error_metrics_1m WHERE group_id = $1`, group.ID)
		_, _ = integrationDB.ExecContext(ctx, `DELETE FROM channel_monitor_v2_metrics_1m WHERE group_id = $1`, group.ID)
		_, _ = integrationDB.ExecContext(ctx, `DELETE FROM channel_monitor_v2_user_metrics_1m WHERE group_id = $1`, group.ID)
		_, _ = integrationDB.ExecContext(ctx, `DELETE FROM groups WHERE id = $1`, group.ID)
	})

	insert := func(requestID, owner, message, body string, businessLimited bool) {
		_, err := integrationDB.ExecContext(ctx, `
			INSERT INTO ops_error_logs (request_id, group_id, platform, model, status_code, error_phase, error_type,
				error_owner, error_source, error_message, error_body, is_business_limited, created_at)
			VALUES ($1, $2, 'openai', 'gpt-5', 429, 'request', 'api_error', $3, 'client_request', $4, $5, $6, $7)`,
			requestID, group.ID, owner, message, body, businessLimited, bucket.Add(10*time.Second))
		require.NoError(t, err)
	}
	insert(fmt.Sprintf("otok-quota-%d", suffix), "client", "API key 额度已用完", `{"code":"API_KEY_QUOTA_EXHAUSTED","message":"API key 额度已用完"}`, true)
	insert(fmt.Sprintf("otok-capacity-%d", suffix), "platform", "Concurrency limit exceeded for account, please retry later", "", true)

	require.NoError(t, repo.RecomputeRange(ctx, bucket, bucket.Add(time.Minute)))

	rows, err := integrationDB.QueryContext(ctx, `SELECT error_category, error_requests FROM channel_monitor_v2_error_metrics_1m WHERE group_id = $1 AND bucket_start = $2`, group.ID, bucket)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	got := map[string]int64{}
	for rows.Next() {
		var category string
		var count int64
		require.NoError(t, rows.Scan(&category, &count))
		got[category] = count
	}
	require.NoError(t, rows.Err())
	require.Equal(t, map[string]int64{"quota_or_balance": 1, "rate_or_capacity": 1}, got)
}
