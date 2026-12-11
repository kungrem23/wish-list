package wishlists

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"wishlist/internal/history"
)

func (s Store) ArchiveDue(ctx context.Context) (int, error) {
	cutoff, err := dbTime(ctx, s.DB)
	if err != nil {
		return 0, err
	}
	const batchSize = 100
	type candidate struct {
		ID      int64
		CloseAt time.Time
	}
	count := 0
	var firstFailure error
	failed := 0
	var after *time.Time
	var afterID int64
	for {
		rows, err := s.DB.Query(ctx, `
			SELECT id, close_at FROM wishlists
			WHERE archived_at IS NULL AND close_at <= $1
			  AND (close_at, id) > (COALESCE($2, '-infinity'::timestamptz), $3)
			ORDER BY close_at, id LIMIT $4
		`, cutoff, after, afterID, batchSize)
		if err != nil {
			return count, errors.Join(archiveFailures(failed, firstFailure), err)
		}
		batch, err := pgx.CollectRows(rows, pgx.RowToStructByPos[candidate])
		if err != nil {
			return count, errors.Join(archiveFailures(failed, firstFailure), err)
		}
		// A separate transaction per list keeps concurrent bookings and failed
		// archives isolated. Collect results in candidate order after all commits.
		const archiveWorkers = 2
		type outcome struct {
			archived bool
			err      error
		}
		results := make([]outcome, len(batch))
		var workers sync.WaitGroup
		for worker := range min(archiveWorkers, len(batch)) {
			workers.Go(func() {
				for i := worker; i < len(batch) && ctx.Err() == nil; i += archiveWorkers {
					results[i].archived, results[i].err = s.archiveIfDue(ctx, batch[i].ID)
				}
			})
		}
		workers.Wait()
		for i, result := range results {
			if result.err != nil {
				failed++
				if firstFailure == nil {
					firstFailure = fmt.Errorf("archive wishlist %d: %w", batch[i].ID, result.err)
				}
			} else if result.archived {
				count++
			}
		}
		if ctx.Err() != nil {
			return count, errors.Join(archiveFailures(failed, firstFailure), ctx.Err())
		}
		if len(batch) < batchSize {
			return count, archiveFailures(failed, firstFailure)
		}
		last := batch[len(batch)-1]
		after, afterID = &last.CloseAt, last.ID
	}
}

func (s Store) archiveIfDue(ctx context.Context, id int64) (bool, error) {
	archived := false
	err := s.withLocked(ctx, "id = $1", []any{id}, func(tx pgx.Tx, l list, now time.Time) error {
		if l.ArchivedAt != nil || l.CloseAt == nil || now.Before(*l.CloseAt) {
			return nil
		}
		if err := archive(ctx, tx, l.ID); err != nil {
			return err
		}
		archived = true
		return nil
	})
	return archived && err == nil, err
}

func (s Store) Archive(ctx context.Context, ownerID, id int64) error {
	return s.withOwnedListLocked(ctx, ownerID, id, func(tx pgx.Tx, l list, now time.Time) error {
		if l.ArchivedAt != nil {
			return nil
		}
		if !l.open(now) {
			return errArchive
		}
		return archive(ctx, tx, l.ID)
	})
}

func archiveFailures(count int, first error) error {
	if count <= 1 {
		return first
	}
	return fmt.Errorf("%d wishlist archive failures (first: %w)", count, first)
}

func archive(ctx context.Context, tx pgx.Tx, id int64) error {
	// At READ COMMITTED this statement sees writes committed while the
	// archiver was waiting on the wishlist row.
	_, err := tx.Exec(ctx, `
		UPDATE gifts g SET visible_in_archive = g.active OR outcome.reserved, gifted = outcome.reserved
		FROM (
			SELECT card.id, r.gift_id IS NOT NULL AS reserved
			FROM gifts card LEFT JOIN reservations r ON r.gift_id = card.id WHERE card.wishlist_id = $1
		) outcome
		WHERE g.id = outcome.id
	`, id)
	if err != nil {
		return err
	}
	if err := history.RecordReservations(ctx, tx, id); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `DELETE FROM reservations r USING gifts g WHERE r.gift_id = g.id AND g.wishlist_id = $1`, id)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE wishlists SET archived_at = clock_timestamp() WHERE id = $1`, id)
	return err
}
