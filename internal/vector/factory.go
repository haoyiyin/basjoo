package vector

import (
	"database/sql"
	"strings"

	"github.com/haoyiyin/basjoo/internal/config"
)

// NewStore selects the configured vector backend. SQLite is the default;
// Qdrant is used only when VECTOR_BACKEND is "qdrant" (case-insensitive).
func NewStore(cfg *config.Config, sqlDB *sql.DB) Store {
	if cfg != nil && strings.EqualFold(strings.TrimSpace(cfg.VectorBackend), "qdrant") {
		return NewQdrantStore(cfg)
	}
	return NewSQLiteStore(sqlDB)
}
