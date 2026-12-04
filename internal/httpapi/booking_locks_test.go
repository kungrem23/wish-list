package httpapi_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

// The first reservation pauses inside the transaction. A different gift must
// still be bookable before the first transaction releases its locks.
func TestPostgresIndependentGiftBookings(t *testing.T) {
	f := setup(t)
	owner, one, two := f.register(t, "Owner"), f.register(t, "One"), f.register(t, "Two")
	list, gifts := f.newList(t, owner, `{"title":"First"}`, `{"title":"Second"}`)
	blocker := f.pauseWrites(t, "INSERT", "reservations")
	_, err := f.db.Exec(f.ctx, fmt.Sprintf(`DROP TRIGGER pause_write ON reservations;
 CREATE TRIGGER pause_write BEFORE INSERT ON reservations FOR EACH ROW
 WHEN (NEW.gift_id=%d) EXECUTE FUNCTION pause_write()`, gifts[0].ID))
	must(t, err)
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- f.call("POST", booking(list, gifts[0]), one, "") }()
	f.waitForLocks(t, "advisory", "", 1)
	status(t, f.call("POST", booking(list, gifts[1]), two, ""), 204)
	must(t, blocker.Commit(f.ctx))
	status(t, <-first, 204)
}

// The booking deadline can pass while a competing transaction holds the gift.
func TestPostgresBookingDeadlineAfterGiftWait(t *testing.T) {
	f := setup(t)
	owner, guest := f.register(t, "Owner"), f.register(t, "Guest")
	list, gifts := f.newList(t, owner, `{"title":"Gift"}`)
	blocker, err := f.db.Begin(f.ctx)
	must(t, err)
	t.Cleanup(func() { _ = blocker.Rollback(context.Background()) })
	_, err = blocker.Exec(f.ctx, "SELECT id FROM gifts WHERE id=$1 FOR NO KEY UPDATE", gifts[0].ID)
	must(t, err)
	closeAt := f.setClose(t, list.ID, "1 second")
	response := make(chan *httptest.ResponseRecorder, 1)
	go func() { response <- f.call("POST", booking(list, gifts[0]), guest, "") }()
	f.waitForLocks(t, "", "FROM gifts WHERE wishlist_id = $1 AND id = $2 FOR NO KEY UPDATE", 1)
	f.waitUntil(t, closeAt)
	must(t, blocker.Commit(f.ctx))
	w := status(t, <-response, 409)
	if !strings.Contains(w.Body.String(), "Бронирование и отмена закрыты") {
		t.Fatal(w.Body)
	}
	var n int
	must(t, f.db.QueryRow(f.ctx, "SELECT count(*) FROM reservations").Scan(&n))
	if n != 0 {
		t.Fatalf("committed %d late bookings", n)
	}
}
