package services

// ChatDataScope 描述聊天流数据的归属列及迁移、删除范围，对齐 services/chat_data_scopes.py。
type ChatDataScope struct {
	Table     string
	Column    string
	Label     string
	DeleteKey string
	Migrate   bool
}

// ChatDataScopes 显式声明全部聊天流归属表，新增表时不得静默漏迁。
var ChatDataScopes = []ChatDataScope{
	{Table: "mai_messages", Column: "session_id", Label: "聊天消息", DeleteKey: "messages", Migrate: true},
	{Table: "tool_records", Column: "session_id", Label: "工具调用", DeleteKey: "tool_records", Migrate: true},
	{Table: "llm_usage", Column: "session_id", Label: "模型用量", Migrate: true},
	{Table: "maisaka_monitor_events", Column: "session_id", Label: "观察记录", DeleteKey: "maisaka_monitor_events", Migrate: true},
	{Table: "expressions", Column: "session_id", Label: "表达", DeleteKey: "expressions", Migrate: true},
	{Table: "file_bindings", Column: "session_id", Label: "附件绑定", DeleteKey: "file_bindings", Migrate: true},
	{Table: "statistics_usage_hourly", Column: "session_id", Label: "用量统计", Migrate: true},
	{Table: "high_frequency_terms", Column: "chat_id", Label: "词频", DeleteKey: "high_frequency_terms", Migrate: true},
	{Table: "sharing_group_members", Column: "session_id", Label: "相通组成员关系", Migrate: true},
	{Table: "maisaka_reply_effects", Column: "session_id", Label: "回复评估记录", Migrate: true},
	{Table: "learned_commands", Column: "session_id", Label: "学习的命令", Migrate: true},
	{Table: "statistics_message_hourly", Column: "chat_id", Label: "消息统计", DeleteKey: "statistics_message_hourly", Migrate: false},
	{Table: "chat_sessions", Column: "session_id", Label: "聊天流记录", DeleteKey: "chat_sessions", Migrate: false},
}

// ChatMigrationScopes 可迁移表及其归属列
var ChatMigrationScopes = buildChatMigrationScopes()

// ChatMigrationExcluded 实例级或独立管理的排除表
var ChatMigrationExcluded = buildChatMigrationExcluded()

// ChatMigrationLabels 迁移计数展示名
var ChatMigrationLabels = buildChatMigrationLabels()

func buildChatMigrationScopes() map[string]string {
	out := make(map[string]string, len(ChatDataScopes))
	for _, entry := range ChatDataScopes {
		if entry.Migrate {
			out[entry.Table] = entry.Column
		}
	}
	return out
}

func buildChatMigrationExcluded() map[string]struct{} {
	out := map[string]struct{}{
		"jargon_learning_records": {},
		"webui_help_turns":        {},
	}
	for _, entry := range ChatDataScopes {
		if !entry.Migrate {
			out[entry.Table] = struct{}{}
		}
	}
	return out
}

func buildChatMigrationLabels() map[string]string {
	out := make(map[string]string, len(ChatDataScopes)+1)
	for _, entry := range ChatDataScopes {
		out[entry.Table] = entry.Label
	}
	out["jargons"] = "黑话"
	return out
}
