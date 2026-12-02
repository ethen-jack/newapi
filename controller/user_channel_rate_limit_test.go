package controller

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupUserChannelRPM(t *testing.T) (*model.Channel, *model.User) {
	t.Helper()
	require.NoError(t, i18n.Init())
	db, dialect := openTaskDialectDatabase(t, &model.Channel{}, &model.Ability{}, &model.User{}, &model.UserChannelRateLimit{}, &model.SystemTask{}, &model.AuditLog{})
	oldDB, oldLog := model.DB, model.LOG_DB
	oldMainType, oldLogType := common.MainDatabaseType(), common.LogDatabaseType()
	oldRedis, oldClient, oldMemory := common.RedisEnabled, common.RDB, common.MemoryCacheEnabled
	common.RedisEnabled, common.MemoryCacheEnabled = false, false
	common.SetDatabaseTypes(dialect, dialect)
	model.DB, model.LOG_DB = db, db
	channel := &model.Channel{Group: "default", Models: "rpm-model", Type: constant.ChannelTypeOpenAI, Name: "rpm-test", Status: common.ChannelStatusEnabled, Key: "fixture"}
	user := &model.User{Id: 7000000 + int(responsesWSTestUserSequence.Add(1)), Username: "rpm-user"}
	t.Cleanup(func() {
		require.NoError(t, db.Where("channel_id = ?", channel.Id).Delete(&model.UserChannelRateLimit{}).Error)
		require.NoError(t, model.ReloadUserChannelRateLimitCache())
		model.DB, model.LOG_DB = oldDB, oldLog
		common.SetDatabaseTypes(oldMainType, oldLogType)
		common.RedisEnabled, common.RDB, common.MemoryCacheEnabled = oldRedis, oldClient, oldMemory
	})
	require.NoError(t, db.Create(channel).Error)
	require.NoError(t, db.Create(user).Error)
	require.NoError(t, db.Create(&model.Ability{ChannelId: channel.Id, Model: "rpm-model", Group: "default", Enabled: true}).Error)
	require.NoError(t, model.ReloadUserChannelRateLimitCache())
	return channel, user
}

func TestUserChannelRPMConfiguration(t *testing.T) {
	channel, user := setupUserChannelRPM(t)
	r := gin.New()
	r.GET("/channel/:id", GetChannelUserRateLimits)
	r.PUT("/channel/:id", UpdateChannelUserRateLimits)
	request := func(method, body string, success bool) map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, fmt.Sprintf("/channel/%d", channel.Id), strings.NewReader(body)))
		require.Equal(t, http.StatusOK, w.Code)
		var result map[string]any
		require.NoError(t, common.Unmarshal(w.Body.Bytes(), &result))
		require.Equal(t, success, result["success"], w.Body.String())
		return result
	}
	lookup := func(id, want int, limited bool) {
		t.Helper()
		rpm, active := model.GetUserChannelRpm(channel.Id, id)
		assert.Equal(t, want, rpm)
		assert.Equal(t, limited, active)
	}
	lookup(user.Id, 0, false)
	request("PUT", fmt.Sprintf(`{"default_rpm":1000000,"users":[{"user_id":%d,"rpm":2}]}`, user.Id), true)
	lookup(user.Id, 2, true)
	lookup(user.Id+1, 1000000, true)
	for _, body := range []string{`{"default_rpm":0}`, `{"default_rpm":1000001}`, `{"users":[{"user_id":1,"rpm":3}]}`, fmt.Sprintf(`{"users":[{"user_id":%d,"rpm":1},{"user_id":%d,"rpm":2}]}`, user.Id, user.Id)} {
		request("PUT", body, false)
		lookup(user.Id, 2, true)
	}
	require.NoError(t, model.DB.Delete(user).Error)
	request("PUT", fmt.Sprintf(`{"default_rpm":30,"users":[{"user_id":%d,"rpm":0}]}`, user.Id), true)
	lookup(user.Id, 0, false)
	lookup(user.Id+1, 30, true)
	data := request("GET", "", true)["data"]
	encoded, err := common.Marshal(data)
	require.NoError(t, err)
	assert.JSONEq(t, fmt.Sprintf(`{"default_rpm":30,"users":[{"user_id":%d,"username":"rpm-user","deleted":true,"rpm":0}]}`, user.Id), string(encoded))
	request("PUT", string(encoded), true)
	request("PUT", `{"default_rpm":null,"users":[]}`, true)
	rows, err := model.GetUserChannelRateLimits(channel.Id)
	require.NoError(t, err)
	assert.Empty(t, rows)
	lookup(user.Id+1, 0, false)
}

func TestUserChannelRPMAdmission(t *testing.T) {
	for _, shared := range []bool{false, true} {
		for _, rpm := range []int{1, 2} {
			t.Run(fmt.Sprintf("redis=%t/rpm=%d", shared, rpm), func(t *testing.T) {
				channel, user := setupUserChannelRPM(t)
				require.NoError(t, model.ReplaceUserChannelRateLimits(channel.Id, []model.UserChannelRateLimit{{Rpm: rpm}}))
				require.NoError(t, model.ReloadUserChannelRateLimitCache())
				c := taskSubmissionTestContext()
				c.Set("id", user.Id)
				if shared {
					client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
					common.RedisEnabled, common.RDB = true, client
					t.Cleanup(func() { _ = client.Close() })
				}
				for range rpm {
					require.Nil(t, service.AdmitUserChannel(c, channel.Id))
				}
				denied := service.AdmitUserChannel(c, channel.Id)
				require.NotNil(t, denied)
				assert.Equal(t, 429, denied.StatusCode)
				assert.Equal(t, types.ErrorCodeUserChannelRateLimited, denied.GetErrorCode())
				assert.True(t, types.IsSkipRetryError(denied))
				require.Nil(t, service.AdmitUserChannel(c, channel.Id+1))
				// A fresh ID: the memory limiter is shared across subtests and
				// user IDs are sequential, so user.Id+1 would be the next subtest's user.
				c.Set("id", 8000000+int(responsesWSTestUserSequence.Add(1)))
				require.Nil(t, service.AdmitUserChannel(c, channel.Id))
				if shared {
					require.NoError(t, common.RDB.Close())
					failed := service.AdmitUserChannel(c, channel.Id)
					require.NotNil(t, failed)
					assert.Equal(t, 500, failed.StatusCode)
					assert.EqualError(t, failed.Err, "rate_limit_check_failed")
					assert.Equal(t, "rate_limit_check_failed", string(failed.GetErrorCode()))
					assert.True(t, types.IsSkipRetryError(failed))
				}
			})
		}
	}
}

func TestUserChannelRPMRedisWindow(t *testing.T) {
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = client.Close() })
	script, err := os.ReadFile("../service/lua/user_channel_rate_limit.lua")
	require.NoError(t, err)
	for i, step := range []struct{ now, allowed int64 }{{1000, 1}, {2000, 1}, {60999, 0}, {61000, 1}, {61000, 0}, {62000, 1}} {
		got, err := client.Eval(t.Context(), string(script), []string{"ucrl:1:2"}, step.now, 60000, 2, i).Int64()
		require.NoError(t, err)
		assert.Equal(t, step.allowed, got, "now_ms=%d", step.now)
	}
}

func TestUserChannelRPMLockedTask(t *testing.T) {
	for _, same := range []bool{true, false} {
		t.Run(fmt.Sprintf("already_admitted=%t", same), func(t *testing.T) {
			channel, user := setupUserChannelRPM(t)
			oldRetries := common.RetryTimes
			common.RetryTimes = 2
			t.Cleanup(func() { common.RetryTimes = oldRetries })
			require.NoError(t, model.ReplaceUserChannelRateLimits(channel.Id, []model.UserChannelRateLimit{{Rpm: 1}}))
			require.NoError(t, model.ReloadUserChannelRateLimitCache())
			c := taskSubmissionTestContext()
			c.Set("id", user.Id)
			c.Set("channel_id", channel.Id)
			if same {
				require.Nil(t, service.AdmitUserChannel(c, channel.Id))
				common.SetContextKey(c, constant.ContextKeyRPMAdmittedChannel, channel.Id)
			} else {
				common.SetContextKey(c, constant.ContextKeyRPMAdmittedChannel, channel.Id+1)
			}
			info := taskSubmissionRelayInfo(nil)
			info.LockedChannel = channel
			calls := 0
			_, failed := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
				calls++
				return nil, service.TaskErrorWrapperLocal(errors.New("busy"), "busy", 429)
			})
			require.NotNil(t, failed)
			assert.Equal(t, 1, calls)
			assert.True(t, failed.LocalError)
			assert.Equal(t, 429, failed.StatusCode)
			assert.Equal(t, "user_channel_rate_limited", failed.Code)
		})
	}
	converted := service.TaskErrorFromAPIError(types.NewErrorWithStatusCode(errors.New("precharge"), types.ErrorCodeModelPriceError, 403, types.ErrOptionWithSkipRetry()))
	assert.False(t, converted.LocalError)
	assert.False(t, converted.NoRetry)
}

func TestUserChannelRPMDistributorAndRetry(t *testing.T) {
	channel, user := setupUserChannelRPM(t)
	const plugin = "rpm-routing-test"
	source := `export const meta = {apiVersion: 1, key: "rpm-routing-test", name: "RPM fixture", version: "1.0.0", author: {name: "Test"}, models: ["rpm-model"], fetchMode: "per_task", protocols: [{name: "openai_responses", supports: ["sync"]}]};
export function buildSubmitRequest() { return {}; }
export function parseSubmitResponse() { return {}; }
export function buildQueryRequest() { return {}; }
export function parseTaskResult() { return {}; }
export function listArtifacts() { return []; }
export function buildContentRequest() { throw new Error("artifact_not_found"); }
export const protocols = {openai_responses: {decodeRequest() { return {kind: "submit"}; }, renderFinal() { return {}; }}};`
	_, err := jsplugin.DefaultRegistry.Register(source, jsplugin.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, jsplugin.DefaultRegistry.Unregister(plugin)) })
	common.MemoryCacheEnabled = true
	model.InitChannelCache()
	t.Cleanup(func() {
		require.NoError(t, model.DB.Where("channel_id = ?", channel.Id).Delete(&model.Ability{}).Error)
		require.NoError(t, model.DB.Delete(channel).Error)
		model.InitChannelCache()
	})
	require.NoError(t, model.ReplaceUserChannelRateLimits(channel.Id, []model.UserChannelRateLimit{{Rpm: 1}}))
	require.NoError(t, model.ReloadUserChannelRateLimitCache())
	r := gin.New()
	r.POST("/v1/responses", func(c *gin.Context) {
		c.Set("id", user.Id)
		common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
	}, middleware.RouteTaskPluginEndpoint(), middleware.Distribute(), func(c *gin.Context) {
		_, preselected := c.Get(jsplugin.ContextKeyRelayEndpoint)
		require.True(t, preselected)
		info := &relaycommon.RelayInfo{OriginModelName: "rpm-model", UsingGroup: "default"}
		param := &service.RetryParam{Ctx: c, TokenGroup: "default", ModelName: "rpm-model", RequestPath: c.Request.URL.Path}
		first, failed := getChannel(c, info, param)
		require.Nil(t, failed)
		require.Equal(t, channel.Id, first.Id)
		param.SetRetry(1)
		info.ChannelMeta = &relaycommon.ChannelMeta{ChannelId: channel.Id}
		_, failed = getChannel(c, info, param)
		require.NotNil(t, failed)
		assert.Equal(t, types.ErrorCodeUserChannelRateLimited, failed.GetErrorCode())
		assert.Equal(t, 429, failed.StatusCode)
		c.Status(http.StatusNoContent)
	})
	for _, status := range []int{204, 429} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"rpm-model","input":"hi"}`))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		require.Equal(t, status, w.Code, w.Body.String())
	}
}

func TestUserChannelRPMResponsesWebSocket(t *testing.T) {
	for _, first := range []bool{true, false} {
		t.Run(fmt.Sprintf("first=%t", first), func(t *testing.T) {
			fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(ws *websocket.Conn, _ *http.Request) {
				for {
					if _, _, err := ws.ReadMessage(); err != nil {
						return
					}
					if err := ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"rpm-response","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)); err != nil {
						return
					}
				}
			})
			require.NoError(t, model.DB.AutoMigrate(&model.UserChannelRateLimit{}))
			require.NoError(t, model.ReplaceUserChannelRateLimits(fixture.channel.Id, []model.UserChannelRateLimit{{Rpm: 1}}))
			require.NoError(t, model.ReloadUserChannelRateLimitCache())
			t.Cleanup(func() {
				fixture.closeAndWait(t)
				require.NoError(t, model.DeleteUserChannelRateLimitsByChannelIDs(nil, []int{fixture.channel.Id}))
				require.NoError(t, model.ReloadUserChannelRateLimitCache())
			})
			payload := []byte(`{"type":"response.create","model":"ws-billing","input":"hi"}`)
			if first {
				c := taskSubmissionTestContext()
				c.Set("id", fixture.user.Id)
				require.Nil(t, service.AdmitUserChannel(c, fixture.channel.Id))
			} else {
				require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, payload))
				require.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
			}
			require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, payload))
			event := readResponsesWSTestEvent(t, fixture.client)
			assert.Equal(t, "error", event["type"])
			assert.EqualValues(t, 429, event["status"])
			assert.Equal(t, "user_channel_rate_limited", event["error"].(map[string]any)["code"])
		})
	}
}
