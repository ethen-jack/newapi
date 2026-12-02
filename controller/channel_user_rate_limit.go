package controller

import (
	"errors"
	"slices"
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const maxUserChannelRPM = 1_000_000

func GetChannelUserRateLimits(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		common.ApiErrorT(c, "Invalid channel ID")
		return
	}
	if _, err := model.GetChannelById(id, false); errors.Is(err, gorm.ErrRecordNotFound) {
		common.ApiErrorT(c, "Channel does not exist")
		return
	} else if err != nil {
		common.ApiError(c, err)
		return
	}
	rows, err := model.GetUserChannelRateLimits(id)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	var defaultRPM *int
	users := make([]gin.H, 0, len(rows))
	var ids []int
	for _, row := range rows {
		if row.UserId > 0 {
			ids = append(ids, row.UserId)
		}
	}
	byID := make(map[int]model.User, len(ids))
	for batch := range slices.Chunk(ids, 200) {
		var records []model.User
		if err := model.DB.Unscoped().Select("id", "username", "deleted_at").Where("id IN ?", batch).Find(&records).Error; err != nil {
			common.ApiError(c, err)
			return
		}
		for _, user := range records {
			byID[user.Id] = user
		}
	}
	for _, row := range rows {
		if row.UserId == 0 {
			defaultRPM = &row.Rpm
			continue
		}
		if user, ok := byID[row.UserId]; ok {
			users = append(users, gin.H{"user_id": row.UserId, "username": user.Username, "rpm": row.Rpm, "deleted": user.DeletedAt.Valid})
		}
	}
	common.ApiSuccess(c, gin.H{"default_rpm": defaultRPM, "users": users})
}

func UpdateChannelUserRateLimits(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		common.ApiErrorT(c, "Invalid channel ID")
		return
	}
	var request *struct {
		DefaultRPM *int `json:"default_rpm"`
		Users      []struct {
			UserID int  `json:"user_id"`
			RPM    *int `json:"rpm"`
		} `json:"users"`
	}
	if err := c.ShouldBindJSON(&request); err != nil || request == nil {
		common.ApiErrorT(c, "Invalid request body")
		return
	}
	rows := make([]model.UserChannelRateLimit, 0, len(request.Users)+1)
	if rpm := request.DefaultRPM; rpm != nil {
		if *rpm < 1 || *rpm > maxUserChannelRPM {
			common.ApiErrorT(c, "Default RPM must be between 1 and 1,000,000")
			return
		}
		rows = append(rows, model.UserChannelRateLimit{Rpm: *rpm})
	}
	seen := make(map[int]bool, len(request.Users))
	for _, user := range request.Users {
		if user.UserID <= 0 || seen[user.UserID] || user.RPM == nil || *user.RPM < 0 || *user.RPM > maxUserChannelRPM {
			common.ApiErrorT(c, "Each user must have a unique ID and an RPM between 0 and 1,000,000")
			return
		}
		seen[user.UserID] = true
		rows = append(rows, model.UserChannelRateLimit{UserId: user.UserID, Rpm: *user.RPM})
	}
	if err := model.ReplaceUserChannelRateLimits(id, rows); errors.Is(err, gorm.ErrRecordNotFound) {
		common.ApiErrorT(c, "Channel does not exist")
		return
	} else if err != nil {
		common.ApiError(c, err)
		return
	}
	err = model.ReloadUserChannelRateLimitCache()
	model.BumpSyncTopic(model.SyncTopicUserChannelRateLimits)
	recordManageAudit(c, "channel.user_rate_limits.update", map[string]any{"channel_id": id, "default_rpm": request.DefaultRPM, "user_count": len(request.Users)})
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, nil)
}
