package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDailyCapTripsAtLimit(t *testing.T) {
	d := newDailyCap(2)
	if d.reached() {
		t.Fatal("fresh cap already reached")
	}
	d.record()
	if d.reached() {
		t.Fatal("reached after 1 of 2")
	}
	d.record()
	if !d.reached() {
		t.Fatal("not reached after 2 of 2")
	}
}

func TestDailyCapResetsOnNewDay(t *testing.T) {
	d := newDailyCap(1)
	d.record()
	if !d.reached() {
		t.Fatal("not reached after 1 of 1")
	}
	d.day = "1999-01-01" // stale day must read as a fresh day
	if d.reached() {
		t.Fatal("stale day still counts toward today")
	}
	d.record()
	if d.day != todayUTC() || d.count != 1 {
		t.Fatalf("record did not roll over: day=%s count=%d", d.day, d.count)
	}
}

// ---------- fake Plane ----------

const (
	testProjectID = "39d0465f-e8ca-4868-addb-630b66e37adc"
	testAPIKey    = "test-key"
)

var testLabelIDs = map[string]string{
	"public":          "f1a67caf-727e-4519-a9a1-487e20fbf82b",
	"website":         "1d8549da-cc01-40b4-83a4-72d2d6fbff31",
	"feature-request": "3e65cb8a-542b-4ead-8dde-373b82631b4b",
	"bug-report":      "8329b17d-a70f-4298-a1bc-1e059209714a",
	"app:stratum":     "16703481-5a26-49b4-be31-a2e53bd5d604",
	"app:bloviate":    "65adc247-741e-47a9-b4e3-6cb0e34bda21",
	"app:enclave":     "89b9339a-ecb5-4ca0-835a-7abe28149a43",
}

const (
	testStateBacklog = "state-backlog"
	testStateStarted = "state-started"
)

type createCall struct {
	Name            string   `json:"name"`
	DescriptionHTML string   `json:"description_html"`
	LabelIDs        []string `json:"label_ids"`
	APIKeyHeader    string
	Path            string
}

type fakePlane struct {
	mu         sync.Mutex
	issues     []planeIssue
	failIssues bool
	creates    []createCall
}

func (f *fakePlane) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/labels/"):
			var refs []namedRef
			for name, id := range testLabelIDs {
				refs = append(refs, namedRef{ID: id, Name: name})
			}
			writeJSON(w, http.StatusOK, map[string]any{"results": refs})
		case strings.HasSuffix(r.URL.Path, "/states/"):
			writeJSON(w, http.StatusOK, map[string]any{"results": []namedRef{
				{ID: testStateBacklog, Name: "Backlog"},
				{ID: testStateStarted, Name: "In Progress"},
			}})
		case strings.HasSuffix(r.URL.Path, "/issues/") && r.Method == http.MethodGet:
			f.mu.Lock()
			fail := f.failIssues
			issues := append([]planeIssue(nil), f.issues...)
			f.mu.Unlock()
			if fail {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"boom"}`))
				return
			}
			if issues == nil {
				issues = []planeIssue{}
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"results":           issues,
				"next_page_results": false,
				"next_cursor":       "",
			})
		case strings.HasSuffix(r.URL.Path, "/issues/") && r.Method == http.MethodPost:
			var call createCall
			if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
				writeErr(w, http.StatusBadRequest, "bad json")
				return
			}
			call.APIKeyHeader = r.Header.Get("X-API-Key")
			call.Path = r.URL.Path
			f.mu.Lock()
			f.creates = append(f.creates, call)
			f.mu.Unlock()
			writeJSON(w, http.StatusCreated, planeIssue{
				ID:         "created-id",
				Name:       call.Name,
				SequenceID: 42,
				State:      testStateBacklog,
				LabelIDs:   call.LabelIDs,
				CreatedAt:  "2026-01-06T00:00:00Z",
			})
		default:
			// Project get: .../projects/{id}/
			writeJSON(w, http.StatusOK, map[string]any{
				"id":         testProjectID,
				"identifier": "SITE",
			})
		}
	})
	return mux
}

func (f *fakePlane) createCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.creates)
}

func (f *fakePlane) lastCreate() createCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.creates[len(f.creates)-1]
}

func newTestServer(fakeURL string) *server {
	cfg := config{
		planeAPIKey:    testAPIKey,
		planeProjectID: testProjectID,
		planeWorkspace: "shippopotamus-labs",
		planeBaseURL:   fakeURL,
		port:           "0",
		dailyLimit:     50,
	}
	return &server{
		cfg:    cfg,
		plane:  newPlaneClient(cfg),
		cache:  &planeCache{},
		submit: newRateLimiter(5, time.Hour),
		daily:  newDailyCap(50),
	}
}

func getList(t *testing.T, s *server, target string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	rec := httptest.NewRecorder()
	s.handleListRequests(rec, req)
	return rec
}

func postSubmit(t *testing.T, s *server, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/requests", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.handleSubmitRequest(rec, req)
	return rec
}

func validSubmit() map[string]any {
	return map[string]any{
		"app":         "stratum",
		"type":        "feature",
		"title":       "Add export button",
		"description": "Please add a CSV export.\n\nSecond paragraph here.",
		"email":       "a@example.com",
		"honeypot":    "",
	}
}

func TestUnconfiguredListAndSubmit(t *testing.T) {
	s := &server{
		cfg:    config{},
		cache:  &planeCache{},
		submit: newRateLimiter(5, time.Hour),
		daily:  newDailyCap(50),
	}
	rec := getList(t, s, "/api/requests")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("X-Requests-Configured"); got != "false" {
		t.Errorf("X-Requests-Configured = %q, want false", got)
	}
	if body := strings.TrimSpace(rec.Body.String()); body != "[]" {
		t.Errorf("GET body = %q, want []", body)
	}

	rec = postSubmit(t, s, validSubmit())
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("POST status = %d, want 503", rec.Code)
	}
}

func TestListFiltersPublicIssues(t *testing.T) {
	fake := &fakePlane{issues: []planeIssue{
		{ID: "i1", Name: "Oldest enclave feature", SequenceID: 1, State: testStateBacklog,
			LabelIDs:  []string{testLabelIDs["public"], testLabelIDs["feature-request"], testLabelIDs["app:enclave"]},
			CreatedAt: "2026-01-01T00:00:00Z"},
		{ID: "i2", Name: "Bloviate bug", SequenceID: 2, State: testStateStarted,
			LabelIDs:  []string{testLabelIDs["public"], testLabelIDs["bug-report"], testLabelIDs["app:bloviate"]},
			CreatedAt: "2026-01-02T00:00:00Z"},
		{ID: "i3", Name: "Newest stratum feature", SequenceID: 3, State: testStateBacklog,
			LabelIDs:  []string{testLabelIDs["public"], testLabelIDs["feature-request"], testLabelIDs["app:stratum"]},
			CreatedAt: "2026-01-03T00:00:00Z"},
		{ID: "i4", Name: "Public but unlabeled", SequenceID: 4, State: testStateBacklog,
			LabelIDs:  []string{testLabelIDs["public"]},
			CreatedAt: "2026-01-04T00:00:00Z"},
		{ID: "i5", Name: "Private stratum feature", SequenceID: 5, State: testStateBacklog,
			LabelIDs:  []string{testLabelIDs["feature-request"], testLabelIDs["app:stratum"]},
			CreatedAt: "2026-01-05T00:00:00Z"},
		{ID: "i6", Name: "Public stratum without type", SequenceID: 6, State: testStateBacklog,
			LabelIDs:  []string{testLabelIDs["public"], testLabelIDs["app:stratum"]},
			CreatedAt: "2026-01-06T00:00:00Z"},
	}}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	s := newTestServer(srv.URL)

	decode := func(rec *httptest.ResponseRecorder) []publicRequest {
		t.Helper()
		if rec.Code != http.StatusOK {
			t.Fatalf("GET status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var out []publicRequest
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode list: %v", err)
		}
		return out
	}

	out := decode(getList(t, s, "/api/requests"))
	wantIDs := []string{"SITE-3", "SITE-2", "SITE-1"}
	if len(out) != len(wantIDs) {
		t.Fatalf("list len = %d (%+v), want %d", len(out), out, len(wantIDs))
	}
	for i, want := range wantIDs {
		if out[i].ID != want {
			t.Errorf("list[%d].ID = %q, want %q (newest-first)", i, out[i].ID, want)
		}
	}
	if out[0].App != "stratum" || out[0].Type != "feature" || out[0].State != "Backlog" {
		t.Errorf("list[0] = %+v, want stratum/feature/Backlog", out[0])
	}
	if out[1].App != "bloviate" || out[1].Type != "bug" || out[1].State != "In Progress" {
		t.Errorf("list[1] = %+v, want bloviate/bug/In Progress", out[1])
	}

	// App filter.
	out = decode(getList(t, s, "/api/requests?app=stratum"))
	if len(out) != 1 || out[0].ID != "SITE-3" {
		t.Errorf("app=stratum list = %+v, want only SITE-3", out)
	}
	// Type filter.
	out = decode(getList(t, s, "/api/requests?type=bug"))
	if len(out) != 1 || out[0].ID != "SITE-2" {
		t.Errorf("type=bug list = %+v, want only SITE-2", out)
	}
	// Unknown filter values.
	if rec := getList(t, s, "/api/requests?app=nope"); rec.Code != http.StatusBadRequest {
		t.Errorf("unknown app status = %d, want 400", rec.Code)
	}
	if rec := getList(t, s, "/api/requests?type=nope"); rec.Code != http.StatusBadRequest {
		t.Errorf("unknown type status = %d, want 400", rec.Code)
	}
}

func TestListUpstreamFailure(t *testing.T) {
	fake := &fakePlane{failIssues: true}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	s := newTestServer(srv.URL)

	rec := getList(t, s, "/api/requests")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("GET status = %d, want 502; body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "could not load requests right now") {
		t.Errorf("body = %s, want load failure message", rec.Body.String())
	}
}

func TestSubmitSuccess(t *testing.T) {
	fake := &fakePlane{}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	s := newTestServer(srv.URL)

	rec := postSubmit(t, s, validSubmit())
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST status = %d, want 201; body = %s", rec.Code, rec.Body.String())
	}
	var resp map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["id"] != "SITE-42" {
		t.Errorf("response id = %q, want SITE-42", resp["id"])
	}
	if fake.createCount() != 1 {
		t.Fatalf("create calls = %d, want 1", fake.createCount())
	}
	call := fake.lastCreate()
	if call.APIKeyHeader != testAPIKey {
		t.Errorf("X-API-Key header = %q, want %q", call.APIKeyHeader, testAPIKey)
	}
	if !strings.Contains(call.Path, testProjectID) {
		t.Errorf("create path = %q, want it to contain project id", call.Path)
	}
	if call.Name != "Add export button" {
		t.Errorf("create name = %q, want title", call.Name)
	}
	wantLabels := []string{
		testLabelIDs["public"],
		testLabelIDs["feature-request"],
		testLabelIDs["app:stratum"],
		testLabelIDs["website"],
	}
	if len(call.LabelIDs) != len(wantLabels) {
		t.Fatalf("label_ids = %v, want %v", call.LabelIDs, wantLabels)
	}
	for i, want := range wantLabels {
		if call.LabelIDs[i] != want {
			t.Errorf("label_ids[%d] = %q, want %q", i, call.LabelIDs[i], want)
		}
	}
	for _, want := range []string{
		"Please add a CSV export.",
		"Second paragraph here.",
		"Submitted via shippopotamuslabs.com",
		"Contact: a@example.com",
	} {
		if !strings.Contains(call.DescriptionHTML, want) {
			t.Errorf("description_html = %q, want it to contain %q", call.DescriptionHTML, want)
		}
	}
}

func TestSubmitEscapesHTML(t *testing.T) {
	fake := &fakePlane{}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	s := newTestServer(srv.URL)

	body := validSubmit()
	body["description"] = "<script>alert(1)</script> please help me"
	body["email"] = ""
	rec := postSubmit(t, s, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST status = %d, want 201; body = %s", rec.Code, rec.Body.String())
	}
	if fake.createCount() != 1 {
		t.Fatalf("create calls = %d, want 1", fake.createCount())
	}
	htmlBody := fake.lastCreate().DescriptionHTML
	if strings.Contains(htmlBody, "<script>") || strings.Contains(htmlBody, "</script>") {
		t.Errorf("description_html contains raw script tag: %q", htmlBody)
	}
	if !strings.Contains(htmlBody, "&lt;script&gt;") {
		t.Errorf("description_html = %q, want escaped script tag", htmlBody)
	}
}

func TestSubmitValidationAndHoneypot(t *testing.T) {
	fake := &fakePlane{}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	cases := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"invalid app", func(b map[string]any) { b["app"] = "nope" }},
		{"invalid type", func(b map[string]any) { b["type"] = "nope" }},
		{"short title", func(b map[string]any) { b["title"] = "ab" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(srv.URL)
			body := validSubmit()
			tc.mutate(body)
			before := fake.createCount()
			rec := postSubmit(t, s, body)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("POST status = %d, want 400; body = %s", rec.Code, rec.Body.String())
			}
			if fake.createCount() != before {
				t.Errorf("fake received a create call for invalid submit")
			}
		})
	}

	t.Run("honeypot", func(t *testing.T) {
		s := newTestServer(srv.URL)
		body := validSubmit()
		body["honeypot"] = "spam"
		before := fake.createCount()
		rec := postSubmit(t, s, body)
		if rec.Code != http.StatusAccepted {
			t.Errorf("POST status = %d, want 202; body = %s", rec.Code, rec.Body.String())
		}
		if fake.createCount() != before {
			t.Errorf("fake received a create call for honeypot submit")
		}
	})
}
