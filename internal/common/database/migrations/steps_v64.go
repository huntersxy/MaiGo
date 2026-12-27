package migration

import "context"

func migrateV64(ctx context.Context, q querier) error {
	exists, err := columnExists(ctx, q, "images", "file_missing_since")
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	colType := "DATETIME"
	if q.Dialect() == DialectPostgres {
		colType = "TIMESTAMP"
	}
	return q.Exec(ctx, "ALTER TABLE images ADD COLUMN file_missing_since "+colType)
}
