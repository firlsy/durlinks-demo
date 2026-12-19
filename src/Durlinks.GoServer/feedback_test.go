package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func feedbackPost(a *App, body, contentType string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/feedback", strings.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	req.RemoteAddr = "203.0.113.9:12345"
	rec := httptest.NewRecorder()
	a.handleCreateFeedback(rec, req)
	return rec
}

func TestFeedbackCreateValidation(t *testing.T) {
	a := newTestApp(t)

	if rec := feedbackPost(a, `{"type":"other","content":"你好"}`, "text/plain"); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("non-JSON content type: got %d want 415", rec.Code)
	}
	if rec := feedbackPost(a, `{"type":"nope","content":"你好"}`, "application/json"); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad type: got %d want 400", rec.Code)
	}
	if rec := feedbackPost(a, `{"type":"other","content":"  "}`, "application/json"); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty content: got %d want 400", rec.Code)
	}
	long := strings.Repeat("字", feedbackContentMax+1)
	if rec := feedbackPost(a, `{"type":"other","content":"`+long+`"}`, "application/json"); rec.Code != http.StatusBadRequest {
		t.Fatalf("overlong content: got %d want 400", rec.Code)
	}
	rec := feedbackPost(a, `{"type":"link_broken","content":"某链接打不开","contact":"a@example.com"}`, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("valid feedback: got %d body %s", rec.Code, rec.Body.String())
	}
	if n := a.feedbackUnreadCount(); n != 1 {
		t.Fatalf("unread = %d want 1", n)
	}
	// Honeypot: fake success, nothing stored.
	rec = feedbackPost(a, `{"type":"other","content":"spam","website":"http://x"}`, "application/json")
	if rec.Code != http.StatusOK || a.feedbackUnreadCount() != 1 {
		t.Fatalf("honeypot: code %d unread %d", rec.Code, a.feedbackUnreadCount())
	}
}

func TestFeedbackSwitchAndMaintenance(t *testing.T) {
	a := newTestApp(t)
	if err := a.saveFeedbackEnabled(false); err != nil {
		t.Fatal(err)
	}
	if rec := feedbackPost(a, `{"type":"other","content":"hi"}`, "application/json"); rec.Code != http.StatusForbidden {
		t.Fatalf("switch off: got %d want 403", rec.Code)
	}
	if err := a.saveFeedbackEnabled(true); err != nil {
		t.Fatal(err)
	}
	fc := a.loadFrontControls()
	fc.MaintenanceEnabled = true
	if err := a.saveFrontControls(fc); err != nil {
		t.Fatal(err)
	}
	if rec := feedbackPost(a, `{"type":"other","content":"hi"}`, "application/json"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("maintenance: got %d want 503", rec.Code)
	}
}

func TestFeedbackHourlyLimit(t *testing.T) {
	a := newTestApp(t)
	if err := a.saveFeedbackHourlyLimit(2); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if rec := feedbackPost(a, `{"type":"other","content":"hi"}`, "application/json"); rec.Code != http.StatusOK {
			t.Fatalf("feedback %d: got %d", i, rec.Code)
		}
	}
	if rec := feedbackPost(a, `{"type":"other","content":"hi"}`, "application/json"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("over limit: got %d want 429", rec.Code)
	}
	// 0 = unlimited.
	if err := a.saveFeedbackHourlyLimit(0); err != nil {
		t.Fatal(err)
	}
	if rec := feedbackPost(a, `{"type":"other","content":"hi"}`, "application/json"); rec.Code != http.StatusOK {
		t.Fatalf("unlimited: got %d", rec.Code)
	}
}

func adminFeedbackReq(method, target string) *http.Request {
	req := httptest.NewRequest(method, target, nil)
	ctx := context.WithValue(req.Context(), claimsKey,
		&JWTClaims{UniqueName: "admin2", Role: "Admin"})
	return req.WithContext(ctx)
}

func TestFeedbackAdminListHandleDelete(t *testing.T) {
	a := newTestApp(t)
	feedbackPost(a, `{"type":"suggestion","content":"建议一"}`, "application/json")
	feedbackPost(a, `{"type":"other","content":"其他二"}`, "application/json")

	rec := httptest.NewRecorder()
	a.handleListFeedback(rec, adminFeedbackReq(http.MethodGet, "/api/admin/feedback?status=unread"))
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Items  []feedbackRow `json:"items"`
		Total  int           `json:"total"`
		Unread int           `json:"unread"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Total != 2 || out.Unread != 2 || len(out.Items) != 2 {
		t.Fatalf("list totals: %+v", out)
	}
	if out.Items[0].TypeLabel == "" {
		t.Fatalf("missing type label: %+v", out.Items[0])
	}
	id := out.Items[0].ID

	req := adminFeedbackReq(http.MethodPost, "/api/admin/feedback/1/handled")
	req.SetPathValue("id", itoa(id))
	rec = httptest.NewRecorder()
	a.handleMarkFeedbackHandled(rec, req)
	if rec.Code != http.StatusOK || a.feedbackUnreadCount() != 1 {
		t.Fatalf("handle: code %d unread %d", rec.Code, a.feedbackUnreadCount())
	}
	var handledBy string
	_ = a.db.sql.QueryRow(`SELECT "HandledBy" FROM "Feedbacks" WHERE "Id" = ?`, id).Scan(&handledBy)
	if handledBy != "admin2" {
		t.Fatalf("HandledBy = %q want admin2", handledBy)
	}

	req = adminFeedbackReq(http.MethodDelete, "/api/admin/feedback/1")
	req.SetPathValue("id", itoa(id))
	rec = httptest.NewRecorder()
	a.handleDeleteFeedback(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	req = adminFeedbackReq(http.MethodDelete, "/api/admin/feedback/9999")
	req.SetPathValue("id", "9999")
	rec = httptest.NewRecorder()
	a.handleDeleteFeedback(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("delete missing: got %d want 404", rec.Code)
	}
	// Audit rows written for handle + delete.
	var auditN int
	_ = a.db.sql.QueryRow(`SELECT COUNT(*) FROM "AuditLog" WHERE "Action" IN (?,?)`,
		auditFeedbackHandle, auditFeedbackDelete).Scan(&auditN)
	if auditN != 2 {
		t.Fatalf("audit rows = %d want 2", auditN)
	}
}
