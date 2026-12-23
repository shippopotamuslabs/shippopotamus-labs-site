// shippopotamus-labs-api: the API behind shippopotamuslabs.com.
//
// Its one job is the public Requests page. Feature requests and bug
// reports live in Plane; this service is the public window onto
// them, governed by labels:
//
//   - An issue is publicly visible ONLY while it carries the "public"
//     label. Removing the label hides it from the site immediately.
//   - Type is a label: "feature-request" or "bug-report".
//   - App is a label: "app:stratum", "app:bloviate", "app:enclave".
//   - Issues submitted from the website are born with "public", the
//     type and app labels, and a "website" source label.
//
// The public list exposes only an issue's identifier, title, app,
// type, state, and date — never descriptions or internal IDs.
//
// Configuration is entirely from the environment: PLANE_API_KEY,
// PLANE_PROJECT_ID, PLANE_WORKSPACE_SLUG, PLANE_API_BASE_URL, PORT
// (default 8080), DAILY_SUBMISSION_LIMIT (default 50). Without
// PLANE_API_KEY the service still runs: the list endpoint returns
// an empty array with an X-Requests-Configured: false header, and
// submissions get a calm 503, so the site can say "requests are
// opening soon".
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const serviceName = "shippopotamus-labs-api"

const (
	defaultPlaneProjectID = "39d0465f-e8ca-4868-addb-630b66e37adc"
	defaultPlaneWorkspace = "shippopotamus-labs"
	defaultPlaneBaseURL   = "https://api.plane.so/api/v1"
)

// ---------- configuration ----------

type config struct {
	planeAPIKey    string
	planeProjectID string
	planeWorkspace string
	planeBaseURL   string
	port           string
	dailyLimit     int
}

func loadConfig() config {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	projectID := os.Getenv("PLANE_PROJECT_ID")
	if projectID == "" {
		projectID = defaultPlaneProjectID
	}
	workspace := os.Getenv("PLANE_WORKSPACE_SLUG")
	if workspace == "" {
		workspace = defaultPlaneWorkspace
	}
	baseURL := os.Getenv("PLANE_API_BASE_URL")
	if baseURL == "" {
		baseURL = defaultPlaneBaseURL
	}
	baseURL = strings.TrimRight(baseURL, "/")
	// Global ceiling on submissions per UTC day, across all IPs.
	dailyLimit := 50
	if v := os.Getenv("DAILY_SUBMISSION_LIMIT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			dailyLimit = n
		}
	}
	return config{
		planeAPIKey:    os.Getenv("PLANE_API_KEY"),
		planeProjectID: projectID,
		planeWorkspace: workspace,
		planeBaseURL:   baseURL,
		port:           port,
		dailyLimit:     dailyLimit,
	}
}

// configured reports whether the Plane integration can run.
func (c config) configured() bool {
	return c.planeAPIKey != "" && c.planeProjectID != ""
}

// ---------- label scheme ----------

const (
	labelPublic  = "public"
	labelWebsite = "website"
)

var typeToLabel = map[string]string{
	"feature": "feature-request",
	"bug":     "bug-report",
}

var labelToType = map[string]string{
	"feature-request": "feature",
	"bug-report":      "bug",
}

var appToLabel = map[string]string{
	"stratum":  "app:stratum",
	"bloviate": "app:bloviate",
	"enclave":  "app:enclave",
}

func neededLabels() []string {
	names := []string{labelPublic, labelWebsite, "feature-request", "bug-report"}
	for _, l := range appToLabel {
		names = append(names, l)
	}
	return names
}

// ---------- Plane cache ----------

type namedRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type planeCache struct {
	mu                sync.Mutex
	labelIDsByName    map[string]string
	labelNamesByID    map[string]string
	stateNamesByID    map[string]string
	projectIdentifier string
}

func (pc *planeCache) resolve(ctx context.Context, client *planeClient) error {
	labels, errLabels := client.listLabels(ctx)
	states, errStates := client.listStates(ctx)
	identifier, errIdent := client.projectIdentifier(ctx)
	if errLabels == nil {
		byName := make(map[string]string, len(labels))
		byID := make(map[string]string, len(labels))
		for _, l := range labels {
			byName[l.Name] = l.ID
			byID[l.ID] = l.Name
		}
		pc.mu.Lock()
		pc.labelIDsByName = byName
		pc.labelNamesByID = byID
		pc.mu.Unlock()
		var missing []string
		for _, name := range neededLabels() {
			if _, ok := byName[name]; !ok {
				missing = append(missing, name)
			}
		}
		if len(missing) > 0 {
			slog.Warn("some Plane labels do not exist yet", "missing", missing)
		}
	}
	if errStates == nil {
		byID := make(map[string]string, len(states))
		for _, s := range states {
			byID[s.ID] = s.Name
		}
		pc.mu.Lock()
		pc.stateNamesByID = byID
		pc.mu.Unlock()
	}
	if errIdent == nil && identifier != "" {
		pc.mu.Lock()
		pc.projectIdentifier = identifier
		pc.mu.Unlock()
	}
	for _, err := range []error{errLabels, errStates, errIdent} {
		if err != nil {
			return err
		}
	}
	return nil
}

// idsFor returns the cached IDs for the given label names. If any is
// missing it attempts one fresh resolution; ok is false when any
// requested label still has no ID.
func (pc *planeCache) idsFor(ctx context.Context, client *planeClient, names ...string) (ids []string, ok bool) {
	get := func() ([]string, bool) {
		pc.mu.Lock()
		defer pc.mu.Unlock()
		out := make([]string, 0, len(names))
		for _, name := range names {
			id, has := pc.labelIDsByName[name]
			if !has {
				return nil, false
			}
			out = append(out, id)
		}
		return out, true
	}
	if ids, ok := get(); ok {
		return ids, true
	}
	if err := pc.resolve(ctx, client); err != nil {
		slog.Error("label resolution failed", "err", err)
		return nil, false
	}
	return get()
}

func (pc *planeCache) labelID(name string) string {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.labelIDsByName[name]
}

func (pc *planeCache) labelName(id string) (string, bool) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	name, ok := pc.labelNamesByID[id]
	return name, ok
}

func (pc *planeCache) stateName(id string) (string, bool) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	name, ok := pc.stateNamesByID[id]
	return name, ok
}

func (pc *planeCache) identifier() string {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.projectIdentifier
}

// ---------- Plane client ----------

type planeClient struct {
	apiKey    string
	baseURL   string
	workspace string
	projectID string
	http      *http.Client
}

func newPlaneClient(cfg config) *planeClient {
	return &planeClient{
		apiKey:    cfg.planeAPIKey,
		baseURL:   strings.TrimRight(cfg.planeBaseURL, "/"),
		workspace: cfg.planeWorkspace,
		projectID: cfg.planeProjectID,
		http:      &http.Client{Timeout: 15 * time.Second},
	}
}

func (c *planeClient) projectPath(suffix string) string {
	return fmt.Sprintf("/workspaces/%s/projects/%s/%s", c.workspace, c.projectID, suffix)
}

func (c *planeClient) do(ctx context.Context, method, path string, body any, out any) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("X-API-Key", c.apiKey)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("plane request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(string(raw))
		if len(snippet) > 512 {
			snippet = snippet[:512]
		}
		return fmt.Errorf("plane status %d: %s", resp.StatusCode, snippet)
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("plane decode: %w", err)
		}
	}
	return nil
}

type listEnvelope[T any] struct {
	Results         []T    `json:"results"`
	NextPageResults bool   `json:"next_page_results"`
	NextCursor      string `json:"next_cursor"`
}

func (e *listEnvelope[T]) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if strings.HasPrefix(trimmed, "[") {
		var arr []T
		if err := json.Unmarshal(data, &arr); err != nil {
			return err
		}
		e.Results = arr
		return nil
	}
	type plain listEnvelope[T]
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	*e = listEnvelope[T](p)
	return nil
}

type planeIssue struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	SequenceID int      `json:"sequence_id"`
	State      string   `json:"state"`
	LabelIDs   []string `json:"label_ids"`
	CreatedAt  string   `json:"created_at"`
}

func (c *planeClient) listLabels(ctx context.Context) ([]namedRef, error) {
	var env listEnvelope[namedRef]
	if err := c.do(ctx, http.MethodGet, c.projectPath("labels/"), nil, &env); err != nil {
		return nil, err
	}
	return env.Results, nil
}

func (c *planeClient) listStates(ctx context.Context) ([]namedRef, error) {
	var env listEnvelope[namedRef]
	if err := c.do(ctx, http.MethodGet, c.projectPath("states/"), nil, &env); err != nil {
		return nil, err
	}
	return env.Results, nil
}

func (c *planeClient) projectIdentifier(ctx context.Context) (string, error) {
	var proj struct {
		Identifier string `json:"identifier"`
	}
	if err := c.do(ctx, http.MethodGet, c.projectPath(""), nil, &proj); err != nil {
		return "", err
	}
	return proj.Identifier, nil
}

func (c *planeClient) listIssues(ctx context.Context) ([]planeIssue, error) {
	var all []planeIssue
	cursor := ""
	for page := 0; page < 10; page++ {
		path := c.projectPath("issues/?per_page=100")
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		var env listEnvelope[planeIssue]
		if err := c.do(ctx, http.MethodGet, path, nil, &env); err != nil {
			return nil, err
		}
		all = append(all, env.Results...)
		if !env.NextPageResults || env.NextCursor == "" {
			break
		}
		cursor = env.NextCursor
	}
	return all, nil
}

func (c *planeClient) createIssue(ctx context.Context, name, descriptionHTML string, labelIDs []string) (planeIssue, error) {
	body := map[string]any{
		"name":             name,
		"description_html": descriptionHTML,
		"label_ids":        labelIDs,
	}
	var iss planeIssue
	if err := c.do(ctx, http.MethodPost, c.projectPath("issues/"), body, &iss); err != nil {
		return planeIssue{}, err
	}
	return iss, nil
}

// ---------- helpers ----------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// buildDescriptionHTML escapes user text, groups lines into
// paragraphs on blank lines, and appends the site footer.
func buildDescriptionHTML(description, email string) string {
	normalized := strings.ReplaceAll(description, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	var paras [][]string
	var cur []string
	for _, line := range strings.Split(normalized, "\n") {
		if strings.TrimSpace(line) == "" {
			if len(cur) > 0 {
				paras = append(paras, cur)
				cur = nil
			}
			continue
		}
		cur = append(cur, line)
	}
	if len(cur) > 0 {
		paras = append(paras, cur)
	}
	var b strings.Builder
	for _, p := range paras {
		escaped := make([]string, len(p))
		for i, line := range p {
			escaped[i] = html.EscapeString(line)
		}
		b.WriteString("<p>")
		b.WriteString(strings.Join(escaped, "<br>"))
		b.WriteString("</p>")
	}
	b.WriteString("<p>Submitted via shippopotamuslabs.com</p>")
	if email != "" {
		b.WriteString("<p>Contact: ")
		b.WriteString(html.EscapeString(email))
		b.WriteString("</p>")
	}
	return b.String()
}

// ---------- CORS ----------

var corsOrigins = map[string]bool{
	"https://shippopotamus-labs.pages.dev": true,
	"https://shippopotamuslabs.com":        true,
	"https://www.shippopotamuslabs.com":    true,
	"http://localhost:5173":                true,
}

func corsAllowed(origin string) bool {
	if corsOrigins[origin] {
		return true
	}
	return strings.HasPrefix(origin, "https://") &&
		strings.HasSuffix(origin, ".shippopotamus-labs.pages.dev")
}

func cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if corsAllowed(origin) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
			w.Header().Set("Access-Control-Expose-Headers", "X-Requests-Configured")
			w.Header().Set("Access-Control-Max-Age", "86400")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ---------- rate limit (submissions) ----------

type rateLimiter struct {
	mu     sync.Mutex
	bucket map[string][]time.Time
	limit  int
	window time.Duration
}

func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	return &rateLimiter{bucket: map[string][]time.Time{}, limit: limit, window: window}
}

func (rl *rateLimiter) allow(ip string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	now := time.Now()
	cutoff := now.Add(-rl.window)
	kept := rl.bucket[ip][:0]
	for _, t := range rl.bucket[ip] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= rl.limit {
		rl.bucket[ip] = kept
		return false
	}
	rl.bucket[ip] = append(kept, now)
	return true
}

// dailyCap counts successful submissions per UTC day.
type dailyCap struct {
	mu    sync.Mutex
	day   string
	count int
	limit int
}

func newDailyCap(limit int) *dailyCap {
	return &dailyCap{limit: limit}
}

func todayUTC() string { return time.Now().UTC().Format("2006-01-02") }

func (d *dailyCap) reached() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.day != todayUTC() {
		return false
	}
	return d.count >= d.limit
}

func (d *dailyCap) record() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.day != todayUTC() {
		d.day = todayUTC()
		d.count = 0
	}
	d.count++
}

func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if ip, _, _ := strings.Cut(xff, ","); ip != "" {
			return strings.TrimSpace(ip)
		}
	}
	return r.RemoteAddr
}

// ---------- requests handlers ----------

type server struct {
	cfg    config
	plane  *planeClient // nil when unconfigured
	cache  *planeCache
	submit *rateLimiter
	daily  *dailyCap
}

type publicRequest struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	App       string `json:"app"`
	Type      string `json:"type"`
	State     string `json:"state"`
	CreatedAt string `json:"createdAt"`
}

// projectIdentifier returns the cached identifier, resolving once on miss.
func (s *server) projectIdentifier(ctx context.Context) string {
	if id := s.cache.identifier(); id != "" {
		return id
	}
	_ = s.cache.resolve(ctx, s.plane)
	return s.cache.identifier()
}

func (s *server) handleListRequests(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.configured() {
		w.Header().Set("X-Requests-Configured", "false")
		writeJSON(w, http.StatusOK, []publicRequest{})
		return
	}
	w.Header().Set("X-Requests-Configured", "true")

	q := r.URL.Query()
	app := q.Get("app")
	typ := q.Get("type")
	if app != "" {
		if _, ok := appToLabel[app]; !ok {
			writeErr(w, http.StatusBadRequest, "unknown app")
			return
		}
	}
	if typ != "" {
		if _, ok := typeToLabel[typ]; !ok {
			writeErr(w, http.StatusBadRequest, "unknown type")
			return
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	issues, err := s.plane.listIssues(ctx)
	if err != nil {
		slog.Error("plane list failed", "err", err)
		writeErr(w, http.StatusBadGateway, "could not load requests right now")
		return
	}

	refreshed := false
	refresh := func() {
		if refreshed {
			return
		}
		refreshed = true
		_ = s.cache.resolve(ctx, s.plane)
	}
	labelName := func(id string) (string, bool) {
		if name, ok := s.cache.labelName(id); ok {
			return name, true
		}
		refresh()
		return s.cache.labelName(id)
	}
	stateName := func(id string) string {
		if name, ok := s.cache.stateName(id); ok {
			return name
		}
		refresh()
		name, _ := s.cache.stateName(id)
		return name
	}

	publicID := s.cache.labelID(labelPublic)
	if publicID == "" {
		refresh()
		publicID = s.cache.labelID(labelPublic)
	}
	identifier := s.projectIdentifier(ctx)

	out := make([]publicRequest, 0, len(issues))
	for _, iss := range issues {
		hasPublic := false
		var appSlug, reqType string
		for _, lid := range iss.LabelIDs {
			name, ok := labelName(lid)
			if publicID != "" {
				if lid == publicID {
					hasPublic = true
				}
			} else if ok && name == labelPublic {
				hasPublic = true
			}
			if !ok {
				continue
			}
			if strings.HasPrefix(name, "app:") {
				appSlug = strings.TrimPrefix(name, "app:")
			}
			if t, ok2 := labelToType[name]; ok2 {
				reqType = t
			}
		}
		if !hasPublic {
			continue
		}
		// A public issue without its app and type labels cannot be
		// presented honestly in the list; leave it out.
		if appSlug == "" || reqType == "" {
			continue
		}
		if app != "" && appSlug != app {
			continue
		}
		if typ != "" && reqType != typ {
			continue
		}
		out = append(out, publicRequest{
			ID:        fmt.Sprintf("%s-%d", identifier, iss.SequenceID),
			Title:     iss.Name,
			App:       appSlug,
			Type:      reqType,
			State:     stateName(iss.State),
			CreatedAt: iss.CreatedAt,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	if len(out) > 100 {
		out = out[:100]
	}
	writeJSON(w, http.StatusOK, out)
}

type submitBody struct {
	App         string `json:"app"`
	Type        string `json:"type"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Email       string `json:"email"`
	Honeypot    string `json:"honeypot"`
}

func runeLen(s string) int { return len([]rune(s)) }

func (s *server) handleSubmitRequest(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.configured() {
		writeErr(w, http.StatusServiceUnavailable, "requests are not configured yet")
		return
	}
	var body submitBody
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "request body must be JSON")
		return
	}
	// Honeypot: a field humans never see or fill. Anything in it is a
	// bot; accept the submission silently and create nothing.
	if strings.TrimSpace(body.Honeypot) != "" {
		writeJSON(w, http.StatusAccepted, map[string]any{"ok": true})
		return
	}
	if !s.submit.allow(clientIP(r)) {
		writeErr(w, http.StatusTooManyRequests, "too many submissions; try again in a while")
		return
	}

	body.Title = strings.TrimSpace(body.Title)
	body.Description = strings.TrimSpace(body.Description)
	body.Email = strings.TrimSpace(body.Email)
	if _, ok := appToLabel[body.App]; !ok {
		writeErr(w, http.StatusBadRequest, "app must be stratum, bloviate, or enclave")
		return
	}
	if _, ok := typeToLabel[body.Type]; !ok {
		writeErr(w, http.StatusBadRequest, "type must be feature or bug")
		return
	}
	if n := runeLen(body.Title); n < 3 || n > 120 {
		writeErr(w, http.StatusBadRequest, "title must be 3-120 characters")
		return
	}
	if n := runeLen(body.Description); n < 10 || n > 4000 {
		writeErr(w, http.StatusBadRequest, "details must be 10-4000 characters")
		return
	}
	if body.Email != "" {
		if _, err := mail.ParseAddress(body.Email); err != nil {
			writeErr(w, http.StatusBadRequest, "email does not look valid")
			return
		}
	}
	if s.daily.reached() {
		writeErr(w, http.StatusTooManyRequests, "the daily submission limit is reached; try again tomorrow or email support@shippopotamuslabs.com")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	labelIDs, ok := s.cache.idsFor(ctx, s.plane,
		labelPublic, typeToLabel[body.Type], appToLabel[body.App], labelWebsite)
	if !ok {
		slog.Error("submission labels unavailable")
		writeErr(w, http.StatusInternalServerError, "could not file the request right now")
		return
	}

	descriptionHTML := buildDescriptionHTML(body.Description, body.Email)
	iss, err := s.plane.createIssue(ctx, body.Title, descriptionHTML, labelIDs)
	if err != nil {
		slog.Error("plane create failed", "err", err)
		writeErr(w, http.StatusBadGateway, "could not file the request right now")
		return
	}
	s.daily.record()
	identifier := s.projectIdentifier(ctx)
	writeJSON(w, http.StatusCreated, map[string]string{
		"id": fmt.Sprintf("%s-%d", identifier, iss.SequenceID),
	})
}

// ---------- misc handlers ----------

func handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		writeErr(w, http.StatusNotFound, "no such route")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"service":   serviceName,
		"endpoints": []string{"GET /healthz", "GET /api/requests", "POST /api/requests"},
	})
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---------- main ----------

func main() {
	cfg := loadConfig()
	s := &server{
		cfg:    cfg,
		cache:  &planeCache{},
		submit: newRateLimiter(5, time.Hour),
		daily:  newDailyCap(cfg.dailyLimit),
	}
	if cfg.configured() {
		s.plane = newPlaneClient(cfg)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if err := s.cache.resolve(ctx, s.plane); err != nil {
				slog.Error("startup plane resolution failed", "err", err)
			} else {
				slog.Info("plane labels resolved")
			}
		}()
	} else {
		slog.Warn("PLANE_API_KEY unset: requests endpoints run unconfigured")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /", handleRoot)
	mux.HandleFunc("GET /healthz", handleHealth)
	mux.HandleFunc("GET /health", handleHealth)
	mux.HandleFunc("GET /api/requests", s.handleListRequests)
	mux.HandleFunc("POST /api/requests", s.handleSubmitRequest)

	addr := ":" + cfg.port
	slog.Info("listening", "service", serviceName, "addr", addr)
	if err := http.ListenAndServe(addr, cors(mux)); err != nil {
		slog.Error("server exited", "err", err)
		os.Exit(1)
	}
}
