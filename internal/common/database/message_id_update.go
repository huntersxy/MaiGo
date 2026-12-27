package memory

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"go.uber.org/zap"
	"gorm.io/gorm"
)

// UpdateMessageID 把旧消息编号替换为新编号，并同步引用它的 reply_to
// 对齐 Python utils_message.py:337-385 的 update_message_id：
// 先按 external_message_id 或 message_id 找到源消息，改其编号，
// 再把 reply_to 指向旧编号的消息改指新编号
func (m *Manager) UpdateMessageID(ctx context.Context, oldMessageID, newMessageID string) error {
	if m == nil || m.db == nil {
		return fmt.Errorf("数据库未初始化")
	}
	oldID := strings.TrimSpace(oldMessageID)
	newID := strings.TrimSpace(newMessageID)
	if oldID == "" || newID == "" {
		return fmt.Errorf("消息编号不能为空")
	}
	if oldID == newID {
		return nil
	}
	return m.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		sourceQuery := tx.Model(&MessageLog{}).Where("external_message_id = ?", oldID)
		if numeric, err := strconv.ParseInt(oldID, 10, 64); err == nil {
			sourceQuery = tx.Model(&MessageLog{}).
				Where("external_message_id = ? OR message_id = ?", oldID, numeric)
		}
		var sources []MessageLog
		if err := sourceQuery.Limit(2).Find(&sources).Error; err != nil {
			return fmt.Errorf("查询待更新消息失败: %w", err)
		}
		if len(sources) == 0 {
			return nil
		}
		if len(sources) > 1 {
			zap.L().Warn("消息 ID 回填命中多条记录，已跳过更新",
				zap.String("old", oldID), zap.String("new", newID))
			return nil
		}
		source := sources[0]
		sessionID := strings.TrimSpace(source.SessionID)
		if sessionID == "" {
			zap.L().Warn("消息 ID 回填缺少会话标识，已跳过更新",
				zap.String("old", oldID), zap.String("new", newID))
			return nil
		}
		var existing int64
		if err := tx.Model(&MessageLog{}).
			Where("session_id = ? AND external_message_id = ?", sessionID, newID).
			Limit(1).Count(&existing).Error; err != nil {
			return fmt.Errorf("检查消息编号失败: %w", err)
		}
		if existing > 0 {
			zap.L().Warn("消息 ID 回填时发现同会话真实 ID 已存在，已跳过更新",
				zap.String("session_id", sessionID), zap.String("old", oldID), zap.String("new", newID))
			return nil
		}
		if err := tx.Model(&MessageLog{}).
			Where("id = ?", source.ID).
			Update("external_message_id", newID).Error; err != nil {
			return fmt.Errorf("更新消息编号失败: %w", err)
		}
		if err := tx.Model(&MessageLog{}).
			Where("session_id = ? AND reply_to = ?", sessionID, oldID).
			Update("reply_to", newID).Error; err != nil {
			return fmt.Errorf("更新引用编号失败: %w", err)
		}
		return nil
	})
}
