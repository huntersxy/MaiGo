package memory

import (
	"fmt"
	"strings"

	"gorm.io/gorm"
)

// EnsurePlatformIdentitySchema 补齐多平台身份字段与消息查询索引。
func EnsurePlatformIdentitySchema(db *gorm.DB) error {
	if db == nil {
		return fmt.Errorf("数据库未初始化")
	}
	isSQLite := db.Dialector == nil || strings.EqualFold(strings.TrimSpace(db.Dialector.Name()), "sqlite")
	if db.Migrator().HasTable("mai_messages") {
		columns := []struct {
			name string
			sql  string
		}{
			{"external_message_id", "ALTER TABLE mai_messages ADD COLUMN external_message_id TEXT NOT NULL DEFAULT ''"},
			{"external_target_id", "ALTER TABLE mai_messages ADD COLUMN external_target_id TEXT NOT NULL DEFAULT ''"},
			{"external_user_id", "ALTER TABLE mai_messages ADD COLUMN external_user_id TEXT NOT NULL DEFAULT ''"},
			{"account_id", "ALTER TABLE mai_messages ADD COLUMN account_id TEXT NOT NULL DEFAULT ''"},
			{"scope", "ALTER TABLE mai_messages ADD COLUMN scope TEXT NOT NULL DEFAULT ''"},
		}
		// SQLite 不支持 ADD COLUMN IF NOT EXISTS；先 HasColumn 再执行通用语句
		for _, column := range columns {
			if db.Migrator().HasColumn("mai_messages", column.name) {
				continue
			}
			if err := db.Exec(column.sql).Error; err != nil {
				return fmt.Errorf("补齐 mai_messages.%s 失败: %w", column.name, err)
			}
		}
		indexes := []string{
			"CREATE INDEX IF NOT EXISTS idx_message_logs_platform_identity ON mai_messages(platform,account_id,external_target_id)",
			"CREATE INDEX IF NOT EXISTS idx_mai_messages_scope_user_time ON mai_messages(conversation_kind, target_id, user_id, timestamp)",
			"CREATE INDEX IF NOT EXISTS idx_mai_messages_session_msg_id ON mai_messages(session_id, message_id)",
			"CREATE INDEX IF NOT EXISTS idx_mai_messages_session_id_id ON mai_messages(session_id, id)",
		}
		if !isSQLite {
			indexes = append(indexes,
				"CREATE INDEX IF NOT EXISTS idx_message_logs_external_message ON mai_messages(platform,external_message_id)",
				"CREATE INDEX IF NOT EXISTS idx_mai_messages_external_id ON mai_messages(external_message_id) WHERE external_message_id <> ''",
			)
		} else {
			// 会话按时间和主键倒序读，计数时直接在索引内排除通知。
			indexes = append(indexes,
				"CREATE INDEX IF NOT EXISTS ix_message_logs_platform_external_message_id ON mai_messages(platform,external_message_id)",
				"CREATE INDEX IF NOT EXISTS idx_mai_messages_norm_ts ON mai_messages(replace(substr(COALESCE(timestamp, ''), 1, 19), 'T', ' '))",
			)
			if db.Migrator().HasColumn("mai_messages", "received_at") {
				indexes = append(indexes,
					"CREATE INDEX IF NOT EXISTS ix_message_logs_received_at ON mai_messages(received_at)",
					"DROP INDEX IF EXISTS idx_mai_messages_received_at",
					"CREATE INDEX IF NOT EXISTS idx_mai_messages_norm_recv_ts ON mai_messages(replace(substr(COALESCE(received_at, timestamp, ''), 1, 19), 'T', ' '))",
					"CREATE INDEX IF NOT EXISTS idx_mai_messages_reply_to ON mai_messages(reply_to) WHERE reply_to IS NOT NULL",
					"CREATE INDEX IF NOT EXISTS idx_mai_messages_session_received_at ON mai_messages(session_id, received_at) WHERE received_at IS NOT NULL",
				)
			}
			indexes = append(indexes,
				"DROP INDEX IF EXISTS idx_message_logs_external_message",
				"CREATE INDEX IF NOT EXISTS idx_mai_messages_external_lookup ON mai_messages(external_message_id,session_id)",
				"DROP INDEX IF EXISTS idx_mai_messages_external_id",
				"CREATE INDEX IF NOT EXISTS idx_mai_messages_session_timeline ON mai_messages(session_id,timestamp,id,external_message_id)",
				"DROP INDEX IF EXISTS idx_mai_messages_session_time",
			)
		}
		for _, statement := range indexes {
			if err := db.Exec(statement).Error; err != nil {
				return fmt.Errorf("补齐 mai_messages 索引失败: %w", err)
			}
		}
	}
	if db.Migrator().HasTable("conversation_transcript") {
		if err := db.Exec("CREATE INDEX IF NOT EXISTS idx_transcript_pending ON conversation_transcript(conversation_kind, target_id, entry_kind, id) WHERE visible_seq IS NULL").Error; err != nil {
			return fmt.Errorf("补齐 conversation_transcript 索引失败: %w", err)
		}
	}
	if db.Migrator().HasTable("images") {
		if err := db.Exec("CREATE INDEX IF NOT EXISTS idx_images_emoji_rank ON images(image_type, is_registered, is_banned, query_count DESC, last_used_time DESC, id DESC)").Error; err != nil {
			return fmt.Errorf("补齐 images 索引失败: %w", err)
		}
	}
	if isSQLite && db.Migrator().HasTable("expressions") {
		if err := db.Exec("CREATE INDEX IF NOT EXISTS idx_expressions_session_style ON expressions(session_id, style)").Error; err != nil {
			return fmt.Errorf("补齐 expressions 索引失败: %w", err)
		}
	}
	if isSQLite && db.Migrator().HasTable("tool_records") {
		for _, statement := range []string{
			"CREATE INDEX IF NOT EXISTS idx_tool_records_tool_name_timestamp ON tool_records(tool_name, timestamp)",
			"CREATE INDEX IF NOT EXISTS idx_tool_records_session_timestamp ON tool_records(session_id, timestamp)",
		} {
			if err := db.Exec(statement).Error; err != nil {
				return fmt.Errorf("补齐 tool_records 索引失败: %w", err)
			}
		}
	}
	if isSQLite && db.Migrator().HasTable("jargon_learning_records") {
		for _, statement := range []string{
			"CREATE INDEX IF NOT EXISTS idx_jargon_learning_records_scope ON jargon_learning_records(scope_kind, scope_id)",
			"CREATE INDEX IF NOT EXISTS idx_jargon_learning_records_session ON jargon_learning_records(session_id)",
		} {
			if err := db.Exec(statement).Error; err != nil {
				return fmt.Errorf("补齐 jargon_learning_records 索引失败: %w", err)
			}
		}
	}
	if isSQLite && db.Migrator().HasTable("llm_usage") {
		for _, statement := range []string{
			"CREATE INDEX IF NOT EXISTS ix_llm_usage_task ON llm_usage(task_name)",
			"DROP INDEX IF EXISTS ix_llm_usage_task_name",
			"CREATE INDEX IF NOT EXISTS idx_llm_usage_norm_ts ON llm_usage(replace(substr(COALESCE(timestamp, ''), 1, 19), 'T', ' '))",
		} {
			if err := db.Exec(statement).Error; err != nil {
				return fmt.Errorf("补齐 llm_usage 索引失败: %w", err)
			}
		}
	}
	if isSQLite && db.Migrator().HasTable("jargons") {
		for _, statement := range []string{
			"CREATE INDEX IF NOT EXISTS ix_jargons_created_timestamp ON jargons(created_timestamp)",
			"DROP INDEX IF EXISTS idx_jargons_created",
		} {
			if err := db.Exec(statement).Error; err != nil {
				return fmt.Errorf("补齐 jargons 索引失败: %w", err)
			}
		}
	}
	if isSQLite && db.Migrator().HasTable("high_frequency_terms") {
		for _, statement := range []string{
			"CREATE INDEX IF NOT EXISTS ix_high_frequency_terms_updated_at ON high_frequency_terms(updated_at)",
			"DROP INDEX IF EXISTS idx_high_frequency_terms_updated",
		} {
			if err := db.Exec(statement).Error; err != nil {
				return fmt.Errorf("补齐 high_frequency_terms 索引失败: %w", err)
			}
		}
	}
	return nil
}
