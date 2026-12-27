package retrieval

// KnowledgeRetrievalPolicy 知识补全的请求级策略，不改写共享检索器的配置
type KnowledgeRetrievalPolicy struct {
	Key             string
	FusionMethod    string
	AlwaysUseSparse bool
}

// KnowledgePolicy 默认知识检索策略
var KnowledgePolicy = KnowledgeRetrievalPolicy{
	Key:             "knowledge-v1",
	FusionMethod:    "weighted_rrf",
	AlwaysUseSparse: true,
}
