// Copyright 2026 The Zendrite Authors
//
// SPDX-License-Identifier: AGPL-3.0-only OR LicenseRef-Element-Commercial
// Please see LICENSE files in the repository root for full details.

package deltas

import (
	"context"
	"database/sql"
	"fmt"
)

// UpRedactionsPublished adds a published column to roomserver_redactions,
// set once a redaction's output events are published, and sets it for every
// redaction already validated, whose output is assumed to have been published.
func UpRedactionsPublished(ctx context.Context, tx *sql.Tx) error {
	var count int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('roomserver_redactions') WHERE name = 'published'`).Scan(&count)
	if err != nil {
		return fmt.Errorf("failed to check column existence: %w", err)
	}
	if count == 0 {
		if _, err = tx.ExecContext(ctx, `ALTER TABLE roomserver_redactions ADD COLUMN published BOOLEAN NOT NULL DEFAULT FALSE;`); err != nil {
			return fmt.Errorf("failed to add published: %w", err)
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE roomserver_redactions SET published = TRUE WHERE validated = 1;`); err != nil {
		return fmt.Errorf("failed to mark validated redactions as published: %w", err)
	}
	return nil
}
