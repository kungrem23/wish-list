package httpapi_test

import (
	"testing"
	"wishlist/internal/wishlists"
)

func TestPostgresArchiveContinuesAfterOneListFails(t *testing.T) {
	f := setup(t)
	owner, friend := f.register(t, "Owner"), f.register(t, "Friend")
	for range 5 {
		list, gifts := f.newList(t, owner, `{"title":"Reserved gift"}`)
		status(t, f.call("POST", booking(list, gifts[0]), friend, ""), 204)
		f.setClose(t, list.ID, "-1 hour")
	}
	_, err := f.db.Exec(f.ctx, `CREATE FUNCTION fail_one_archive() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'simulated archive failure'; END $$;
 CREATE TRIGGER fail_one_archive BEFORE UPDATE OF archived_at ON wishlists
 FOR EACH ROW WHEN (NEW.id=2) EXECUTE FUNCTION fail_one_archive()`)
	must(t, err)
	store := wishlists.Store{DB: f.db}
	count, err := store.ArchiveDue(f.ctx)
	if count != 4 || err == nil {
		t.Fatalf("want 4 commits and 1 error, got %d and %v", count, err)
	}
	var history, remaining, failedList int
	must(t, f.db.QueryRow(f.ctx, `SELECT (SELECT count(*) FROM gift_history), count(*), min(g.wishlist_id)
 FROM reservations r JOIN gifts g ON g.id=r.gift_id`).Scan(&history, &remaining, &failedList))
	if history != 4 || remaining != 1 || failedList != 2 {
		t.Fatalf("history=%d remaining=%d failed list=%d", history, remaining, failedList)
	}
	_, err = f.db.Exec(f.ctx, "DROP TRIGGER fail_one_archive ON wishlists")
	must(t, err)
	count, err = store.ArchiveDue(f.ctx)
	must(t, err)
	if count != 1 {
		t.Fatalf("want 1 successful retry, got %d", count)
	}
}
