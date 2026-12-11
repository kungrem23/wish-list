package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMetricsHTTPRoutes(t *testing.T) {
	h := Handler(nil, false)
	request := func(method, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		return w
	}
	request("GET", "/api/v1/shared/secret-one")
	request("GET", "/api/v1/shared/secret-two?after=private")
	request("CUSTOM", "/secret-three")
	request("GET", "/metrics")
	w := request("GET", "/metrics")
	body := w.Body.String()
	for _, want := range []string{
		`http_server_requests_total{method="GET",route="/api/v1/shared/{token}",status_code="401"} 2`,
		`http_server_requests_total{method="OTHER",route="unmatched",status_code="404"} 1`,
		`http_server_request_duration_seconds_count{method="GET",route="/api/v1/shared/{token}"} 2`,
		`wishlist_photo_upload_slots_capacity 4`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing metric %q", want)
		}
	}
	for _, unexpected := range []string{"secret-", "private", "CUSTOM", `route="/metrics"`, `method="GET",route="unmatched"`} {
		if strings.Contains(body, unexpected) {
			t.Errorf("unexpected label value %q", unexpected)
		}
	}
}

func TestUploadSlotMetrics(t *testing.T) {
	slots := make(chan struct{}, 1)
	a := api{
		uploadSlots:  slots,
		uploadLimits: &authAttemptLimit{attempts: 1, keys: make(map[string]authAttempts)},
		metrics:      newAPIMetrics(nil, slots),
	}
	check := func(sample string) {
		t.Helper()
		w := httptest.NewRecorder()
		a.metrics.handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		if !strings.Contains(w.Body.String(), sample+"\n") {
			t.Errorf("missing sample %q", sample)
		}
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	release, err := a.beginPhotoUpload(w, r, 1)
	if err != nil {
		t.Fatal(err)
	}
	check("wishlist_photo_upload_slots_used 1")
	if _, err := a.beginPhotoUpload(w, r, 1); err == nil {
		t.Fatal("expected per-user rate limit")
	}
	check("wishlist_photo_upload_slot_rejections_total 0")
	if _, err := a.beginPhotoUpload(w, r, 2); err == nil {
		t.Fatal("expected slot rejection")
	}
	check("wishlist_photo_upload_slot_rejections_total 1")
	release()
	check("wishlist_photo_upload_slots_used 0")
}
