package model

import (
	"slices"
	"sync"

	"github.com/QuantumNous/new-api/common"

	"gorm.io/gorm"
)

// UserChannelRateLimit stores a per-user RPM cap for one channel.
// UserId 0 is the channel's default RPM. Rpm 0 on a real user is an exemption.
type UserChannelRateLimit struct {
	Id        int   `json:"id" gorm:"primaryKey"`
	ChannelId int   `json:"channel_id" gorm:"uniqueIndex:idx_ucrl_channel_user,priority:1"`
	UserId    int   `json:"user_id" gorm:"uniqueIndex:idx_ucrl_channel_user,priority:2;index:idx_ucrl_user"`
	Rpm       int   `json:"rpm"`
	UpdatedAt int64 `json:"updated_at"`
}

var (
	userChannelRateLimitCache      = make(map[int]map[int]int)
	userChannelRateLimitCacheMutex sync.RWMutex
	userChannelReloadMutex         sync.Mutex
)

func GetUserChannelRpm(channelId, userId int) (rpm int, limited bool) {
	userChannelRateLimitCacheMutex.RLock()
	defer userChannelRateLimitCacheMutex.RUnlock()
	users, ok := userChannelRateLimitCache[channelId]
	if !ok {
		return 0, false
	}
	if rpm, ok := users[userId]; ok {
		return rpm, rpm > 0
	}
	if rpm, ok := users[0]; ok {
		return rpm, rpm > 0
	}
	return 0, false
}

func ReloadUserChannelRateLimitCache() error {
	userChannelReloadMutex.Lock()
	defer userChannelReloadMutex.Unlock()
	var rows []UserChannelRateLimit
	if err := DB.Find(&rows).Error; err != nil {
		return err
	}
	next := make(map[int]map[int]int, len(rows))
	for _, row := range rows {
		users, ok := next[row.ChannelId]
		if !ok {
			users = make(map[int]int)
			next[row.ChannelId] = users
		}
		users[row.UserId] = row.Rpm
	}
	userChannelRateLimitCacheMutex.Lock()
	userChannelRateLimitCache = next
	userChannelRateLimitCacheMutex.Unlock()
	return nil
}

func GetUserChannelRateLimits(channelId int) ([]UserChannelRateLimit, error) {
	var rows []UserChannelRateLimit
	err := DB.Where("channel_id = ?", channelId).Order("user_id").Find(&rows).Error
	return rows, err
}

// ReplaceUserChannelRateLimits replaces all rows for a channel.
// The caller must ReloadUserChannelRateLimitCache and BumpSyncTopic(SyncTopicUserChannelRateLimits).
func ReplaceUserChannelRateLimits(channelId int, rows []UserChannelRateLimit) error {
	now := common.GetTimestamp()
	return DB.Transaction(func(tx *gorm.DB) error {
		var channel Channel
		if err := lockForUpdate(tx).Select("id").First(&channel, channelId).Error; err != nil {
			return err
		}
		var ids []int
		for _, row := range rows {
			if row.UserId > 0 {
				ids = append(ids, row.UserId)
			}
		}
		slices.Sort(ids)
		for batch := range slices.Chunk(ids, 200) {
			var found []int
			if err := lockForUpdate(tx).Unscoped().Model(&User{}).Where("id IN ?", batch).Order("id").Pluck("id", &found).Error; err != nil {
				return err
			}
			if len(found) != len(batch) {
				return common.NewMessage("User does not exist")
			}
		}
		if err := tx.Where("channel_id = ?", channelId).Delete(&UserChannelRateLimit{}).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		for i := range rows {
			rows[i].Id = 0
			rows[i].ChannelId = channelId
			rows[i].UpdatedAt = now
		}
		return tx.CreateInBatches(&rows, 150).Error
	})
}

// DeleteUserChannelRateLimitsByChannelIDs deletes rate-limit rows for the given channels.
// The caller must ReloadUserChannelRateLimitCache and BumpSyncTopic(SyncTopicUserChannelRateLimits).
func DeleteUserChannelRateLimitsByChannelIDs(tx *gorm.DB, ids []int) error {
	if len(ids) == 0 {
		return nil
	}
	if tx == nil {
		tx = DB
	}
	return tx.Where("channel_id IN ?", ids).Delete(&UserChannelRateLimit{}).Error
}

// DeleteUserChannelRateLimitsByUserID deletes rate-limit rows for the given user.
// The caller must ReloadUserChannelRateLimitCache and BumpSyncTopic(SyncTopicUserChannelRateLimits).
func DeleteUserChannelRateLimitsByUserID(tx *gorm.DB, userId int) error {
	if tx == nil {
		tx = DB
	}
	return tx.Where("user_id = ?", userId).Delete(&UserChannelRateLimit{}).Error
}
