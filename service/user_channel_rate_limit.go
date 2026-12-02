package service

import (
	_ "embed"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"

	"github.com/gin-gonic/gin"
)

const (
	userChannelRateLimitWindowSeconds        = 60
	userChannelRateLimitWindowMs             = int64(userChannelRateLimitWindowSeconds * 1000)
	ErrorCodeUserChannelRateLimitCheckFailed = types.ErrorCode("rate_limit_check_failed")
)

//go:embed lua/user_channel_rate_limit.lua
var userChannelRateLimitScript string

var (
	userChannelMemoryLimiter     common.InMemoryRateLimiter
	userChannelMemoryLimiterOnce sync.Once
)

func initUserChannelMemoryLimiter() {
	userChannelMemoryLimiterOnce.Do(func() {
		userChannelMemoryLimiter.Init(common.RateLimitKeyExpirationDuration)
	})
}

// AdmitUserChannel checks and records one request against the channel's per-user RPM.
// Unconfigured limits and unlimited users are allowed without counting.
func AdmitUserChannel(c *gin.Context, channelId int) *types.NewAPIError {
	userId := c.GetInt("id")
	if userId == 0 {
		return nil
	}
	rpm, limited := model.GetUserChannelRpm(channelId, userId)
	if !limited {
		return nil
	}
	key := fmt.Sprintf("ucrl:%d:%d", channelId, userId)
	allowed := true
	if common.RedisEnabled {
		member := c.GetString(common.RequestIdKey) + ":" + common.GetUUID()
		nowMs := time.Now().UnixMilli()
		result, err := common.RDB.Eval(
			c.Request.Context(),
			userChannelRateLimitScript,
			[]string{key},
			nowMs,
			userChannelRateLimitWindowMs,
			rpm,
			member,
		).Int64()
		if err != nil {
			common.SysError(common.LogText("user channel rate limit redis error: %s", err.Error()))
			return types.NewErrorWithStatusCode(errors.New("rate_limit_check_failed"), ErrorCodeUserChannelRateLimitCheckFailed, http.StatusInternalServerError, types.ErrOptionWithSkipRetry())
		}
		allowed = result == 1
	} else {
		initUserChannelMemoryLimiter()
		allowed = userChannelMemoryLimiter.Request(key, rpm, userChannelRateLimitWindowSeconds)
	}
	if !allowed {
		return types.NewErrorWithStatusCode(
			errors.New(i18n.T(c, i18n.MsgUserChannelRateLimited, map[string]any{"Max": rpm})),
			types.ErrorCodeUserChannelRateLimited,
			http.StatusTooManyRequests,
			types.ErrOptionWithSkipRetry(),
		)
	}
	return nil
}
