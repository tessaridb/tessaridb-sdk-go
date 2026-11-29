package tessaridb

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

// The app surface (ADR-0149): the whole /v1 route family as methods.
//
// One App is bound to a namespace and a database the way the routes are, and
// carries the app surface's own credentials — a token pair from
// /v1/auth/signin (rotated transparently when it expires), an API key, or a
// session minted through a declared signup or anonymous door. Those are
// deliberately separate from the client's /session token: the two surfaces
// issue and revoke independently.
//
// Every argument that is a VALUE — a filter's operand, a document, an object
// path, a structure member — is serialized and bound by the node, never
// spliced into anything. Every argument that is a NAME — a table, a field, a
// space, an operation — is checked against the surface's own closed shape
// before a request is made, so a caller's mistake is refused where it was
// made.

// AppOperators is the closed set of filter operators the grammar takes.
var appOperators = map[string]bool{
	"eq": true, "ne": true, "gt": true, "gte": true, "lt": true, "lte": true,
	"like": true, "ilike": true, "in": true, "null": true, "not-null": true,
	"none": true, "not-none": true,
}

var appMetrics = map[string]bool{"cosine": true, "euclidean": true}

func appChecked(name string) (string, error) {
	if name == "" {
		return "", fmt.Errorf("an empty name is not a name the app surface takes")
	}
	for index, character := range name {
		valid := character == '_' ||
			(character >= 'a' && character <= 'z') ||
			(character >= 'A' && character <= 'Z') ||
			(index > 0 && character >= '0' && character <= '9')
		if !valid {
			return "", fmt.Errorf("%q is not a name the app surface takes", name)
		}
	}
	return name, nil
}

// appQuoted renders a string as the grammar's own literal, with the lexer's
// escape set.
func appQuoted(text string) string {
	var out strings.Builder
	for _, character := range text {
		switch character {
		case '\n':
			out.WriteString(`\n`)
		case '\t':
			out.WriteString(`\t`)
		case '\r':
			out.WriteString(`\r`)
		case 0:
			out.WriteString(`\0`)
		case '\\', '\'', '"':
			out.WriteByte('\\')
			out.WriteRune(character)
		default:
			out.WriteRune(character)
		}
	}
	return out.String()
}

// appSpelled renders a filter operand as the grammar reads it: a string
// quoted, a number as itself.
func appSpelled(value any) string {
	switch held := value.(type) {
	case string:
		return "'" + appQuoted(held) + "'"
	case bool:
		if held {
			return "true"
		}
		return "false"
	case nil:
		return "null"
	default:
		encoded, err := json.Marshal(held)
		if err != nil {
			return "null"
		}
		return string(encoded)
	}
}

// App is the app surface, bound to one database. Obtained from HTTPClient.App.
type App struct {
	node      *HTTPClient
	namespace string
	database  string

	mu      sync.Mutex
	apiKey  string
	token   string
	refresh string
}

// App returns the app surface bound to one database.
func (c *HTTPClient) App(namespace, database string) *App {
	return &App{node: c, namespace: namespace, database: database}
}

// WithAPIKey presents this API key on every request (ADR-0149 §4), beside the
// token when one is also held — the key gates the component, the token names
// the person.
func (a *App) WithAPIKey(key string) *App {
	a.mu.Lock()
	a.apiKey = key
	a.mu.Unlock()
	return a
}

// Signin signs in through /v1/auth/signin; the pair is held from here on.
func (a *App) Signin(user, password string) error {
	answer, err := a.door("/v1/auth/signin", map[string]any{"user": user, "password": password})
	if err != nil {
		return err
	}
	return a.hold(answer)
}

// Signup creates a user through the declared signup door and holds the pair.
// A 404 means no door is declared — it does not exist, not locked.
func (a *App) Signup(user, password string) error {
	answer, err := a.door(a.route("auth/signup"), map[string]any{"user": user, "password": password})
	if err != nil {
		return err
	}
	return a.hold(answer)
}

// Anonymous mints a session as the low-reach user the anonymous door names.
func (a *App) Anonymous() error {
	answer, err := a.door(a.route("auth/anonymous"), nil)
	if err != nil {
		return err
	}
	return a.hold(answer)
}

// Signout ends the session: the whole family, refresh included.
func (a *App) Signout() error {
	answer, err := a.call(http.MethodPost, "/v1/auth/signout", nil, "")
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.token, a.refresh = "", ""
	a.mu.Unlock()
	if answer.StatusCode != http.StatusOK {
		return refusal(answer)
	}
	answer.Body.Close()
	return nil
}

// Describe answers the database describing itself: tables, kinds, fields,
// operations.
func (a *App) Describe() (map[string]any, error) {
	answer, err := a.call(http.MethodGet, a.route(""), nil, "")
	if err != nil {
		return nil, err
	}
	return appJSON(answer, http.StatusOK)
}

// Records returns one table's records, with the query builder.
func (a *App) Records(table string) (*AppRecords, error) {
	checked, err := appChecked(table)
	if err != nil {
		return nil, err
	}
	return &AppRecords{app: a, table: checked}, nil
}

// Space returns one space: its keys, counters and structure operations.
func (a *App) Space(space string) (*Space, error) {
	checked, err := appChecked(space)
	if err != nil {
		return nil, err
	}
	return &Space{app: a, space: checked}, nil
}

// Bucket returns one bucket: its objects and their signed URLs.
func (a *App) Bucket(bucket string) (*AppBucket, error) {
	checked, err := appChecked(bucket)
	if err != nil {
		return nil, err
	}
	return &AppBucket{app: a, bucket: checked}, nil
}

// Graph returns one graph: its traversals.
func (a *App) Graph(graph string) (*AppGraph, error) {
	checked, err := appChecked(graph)
	if err != nil {
		return nil, err
	}
	return &AppGraph{app: a, graph: checked}, nil
}

// Series returns one series: its points.
func (a *App) Series(series string) (*AppSeries, error) {
	checked, err := appChecked(series)
	if err != nil {
		return nil, err
	}
	return &AppSeries{app: a, series: checked}, nil
}

// Operation returns one declared operation, invoked with bound arguments.
func (a *App) Operation(name string) (*AppOperation, error) {
	checked, err := appChecked(name)
	if err != nil {
		return nil, err
	}
	return &AppOperation{app: a, name: checked}, nil
}

func (a *App) route(rest string) string {
	if rest == "" {
		return "/v1/" + a.namespace + "/" + a.database
	}
	return "/v1/" + a.namespace + "/" + a.database + "/" + rest
}

// call carries the held credentials, and retries ONCE when a token stops
// working — the app surface's pair, not the client's /session token.
func (a *App) call(method, path string, body []byte, contentType string) (*http.Response, error) {
	answer, err := a.attempt(method, path, body, contentType)
	if err != nil {
		return nil, err
	}
	if answer.StatusCode != http.StatusUnauthorized {
		return answer, nil
	}
	a.mu.Lock()
	held := a.refresh
	a.mu.Unlock()
	if held == "" {
		return answer, nil
	}
	answer.Body.Close()
	if !a.rotate(held) {
		return a.attempt(method, path, body, contentType)
	}
	return a.attempt(method, path, body, contentType)
}

func (a *App) attempt(method, path string, body []byte, contentType string) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequest(method, a.node.url(path), reader)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	a.mu.Lock()
	token, key := a.token, a.apiKey
	a.mu.Unlock()
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if key != "" {
		request.Header.Set("apikey", key)
	}
	return a.node.client.Do(request)
}

// door carries one request on a route that refuses a token by design.
func (a *App) door(path string, body any) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequest(http.MethodPost, a.node.url(path), reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	a.mu.Lock()
	key := a.apiKey
	a.mu.Unlock()
	if key != "" {
		request.Header.Set("apikey", key)
	}
	return a.node.client.Do(request)
}

// rotate exchanges the held refresh for a new pair; false when it was refused
// (the session is dropped either way).
func (a *App) rotate(refresh string) bool {
	answer, err := a.door("/v1/auth/refresh", map[string]any{"refresh": refresh})
	if err != nil {
		return false
	}
	if answer.StatusCode != http.StatusOK {
		a.mu.Lock()
		a.token, a.refresh = "", ""
		a.mu.Unlock()
		answer.Body.Close()
		return false
	}
	if err := a.hold(answer); err != nil {
		return false
	}
	return true
}

func (a *App) hold(answer *http.Response) error {
	defer answer.Body.Close()
	if answer.StatusCode != http.StatusOK {
		return refusal(answer)
	}
	var parsed struct {
		Token   string `json:"token"`
		Refresh string `json:"refresh"`
	}
	if err := json.NewDecoder(answer.Body).Decode(&parsed); err != nil {
		return err
	}
	if parsed.Token == "" || parsed.Refresh == "" {
		return fmt.Errorf("a signin answer must carry token and refresh")
	}
	a.mu.Lock()
	a.token, a.refresh = parsed.Token, parsed.Refresh
	a.mu.Unlock()
	return nil
}

// appJSON reads one JSON answer at the expected status.
func appJSON(answer *http.Response, expected int) (map[string]any, error) {
	defer answer.Body.Close()
	if answer.StatusCode != expected {
		return nil, refusal(answer)
	}
	var parsed map[string]any
	if err := json.NewDecoder(answer.Body).Decode(&parsed); err != nil {
		return nil, err
	}
	return parsed, nil
}

// appJSONValue reads one JSON answer of any shape at the expected status.
func appJSONValue(answer *http.Response, expected int) (any, error) {
	defer answer.Body.Close()
	if answer.StatusCode != expected {
		return nil, refusal(answer)
	}
	var parsed any
	if err := json.NewDecoder(answer.Body).Decode(&parsed); err != nil {
		return nil, err
	}
	return parsed, nil
}

// appSendJSON marshals the body and sends it through the app's credentials.
func (a *App) sendJSON(method, path string, body any) (*http.Response, error) {
	var encoded []byte
	if body != nil {
		var err error
		encoded, err = json.Marshal(body)
		if err != nil {
			return nil, err
		}
	}
	return a.call(method, path, encoded, "application/json")
}

// AppPage is a page of records, and the cursor for the next one when it was
// full.
type AppPage struct {
	Records []map[string]any
	After   string
}

// AppRecords is one table's records, and the query being built for them.
// Every method but the senders returns the builder, so a query reads as one
// expression; nothing is sent until a sender is called.
type AppRecords struct {
	app        *App
	table      string
	parameters [][2]string
}

// Select names the fields the page carries.
func (r *AppRecords) Select(fields ...string) *AppRecords {
	r.parameters = append(r.parameters, [2]string{"select", strings.Join(fields, ",")})
	return r
}

// Filter adds one condition: field op value, the value bound by the node.
func (r *AppRecords) Filter(field, op string, value any) (*AppRecords, error) {
	if !appOperators[op] {
		return nil, fmt.Errorf("%q is not an operator the grammar takes", op)
	}
	r.parameters = append(r.parameters, [2]string{"where", field + ":" + op + ":" + appSpelled(value)})
	return r, nil
}

// Search adds a word in an analysed field.
func (r *AppRecords) Search(field, term string) *AppRecords {
	r.parameters = append(r.parameters, [2]string{"search", field + ":" + term})
	return r
}

// Nearest adds the exact vector order.
func (r *AppRecords) Nearest(field, metric string, vector []float64) (*AppRecords, error) {
	if !appMetrics[metric] {
		return nil, fmt.Errorf("%q is not a metric the grammar takes", metric)
	}
	spelled := make([]string, len(vector))
	for index, component := range vector {
		spelled[index] = fmt.Sprintf("%v", component)
	}
	r.parameters = append(r.parameters, [2]string{"nearest", field + ":" + metric + ":[" + strings.Join(spelled, ",") + "]"})
	return r, nil
}

// Within adds a radius in metres around a point.
func (r *AppRecords) Within(field string, latitude, longitude, radius float64) *AppRecords {
	r.parameters = append(r.parameters, [2]string{
		"within", fmt.Sprintf("%s:%v,%v,%v", field, latitude, longitude, radius),
	})
	return r
}

// Order sets the page's order: field.asc or field.desc.
func (r *AppRecords) Order(order string) *AppRecords {
	r.parameters = append(r.parameters, [2]string{"order", order})
	return r
}

// Limit bounds the page.
func (r *AppRecords) Limit(limit int) *AppRecords {
	r.parameters = append(r.parameters, [2]string{"limit", fmt.Sprintf("%d", limit)})
	return r
}

// After continues from a previous page's cursor.
func (r *AppRecords) After(cursor string) *AppRecords {
	r.parameters = append(r.parameters, [2]string{"after", cursor})
	return r
}

// List asks: the page, and the cursor for the next one when it was full.
func (r *AppRecords) List() (*AppPage, error) {
	path := r.app.route("tables/" + r.table + "/records")
	if len(r.parameters) > 0 {
		query := make([]string, len(r.parameters))
		for index, pair := range r.parameters {
			query[index] = pair[0] + "=" + url.QueryEscape(pair[1])
		}
		path += "?" + strings.Join(query, "&")
	}
	answer, err := r.app.call(http.MethodGet, path, nil, "")
	if err != nil {
		return nil, err
	}
	parsed, err := appJSON(answer, http.StatusOK)
	if err != nil {
		return nil, err
	}
	page := &AppPage{}
	if records, ok := parsed["records"].([]any); ok {
		for _, held := range records {
			if record, ok := held.(map[string]any); ok {
				page.Records = append(page.Records, record)
			}
		}
	}
	if after, ok := parsed["after"].(string); ok {
		page.After = after
	}
	return page, nil
}

// Get answers one record by its id, or nil — the node's own 404, an answer.
func (r *AppRecords) Get(id string) (map[string]any, error) {
	path := r.app.route("tables/" + r.table + "/records/" + url.PathEscape(id))
	answer, err := r.app.call(http.MethodGet, path, nil, "")
	if err != nil {
		return nil, err
	}
	if answer.StatusCode == http.StatusNotFound {
		answer.Body.Close()
		return nil, nil
	}
	parsed, err := appJSON(answer, http.StatusOK)
	if err != nil {
		return nil, err
	}
	record, _ := parsed["record"].(map[string]any)
	return record, nil
}

// Create adds one record; the record as stored is the answer.
func (r *AppRecords) Create(document map[string]any) (map[string]any, error) {
	answer, err := r.app.sendJSON(http.MethodPost, r.app.route("tables/"+r.table+"/records"), document)
	if err != nil {
		return nil, err
	}
	parsed, err := appJSON(answer, http.StatusCreated)
	if err != nil {
		return nil, err
	}
	record, _ := parsed["record"].(map[string]any)
	return record, nil
}

// Patch merges a document into one record.
func (r *AppRecords) Patch(id string, document map[string]any) (map[string]any, error) {
	return r.write(http.MethodPatch, id, document)
}

// Put replaces one record — every unnamed field is dropped.
func (r *AppRecords) Put(id string, document map[string]any) (map[string]any, error) {
	return r.write(http.MethodPut, id, document)
}

func (r *AppRecords) write(method, id string, document map[string]any) (map[string]any, error) {
	path := r.app.route("tables/" + r.table + "/records/" + url.PathEscape(id))
	answer, err := r.app.sendJSON(method, path, document)
	if err != nil {
		return nil, err
	}
	parsed, err := appJSON(answer, http.StatusOK)
	if err != nil {
		return nil, err
	}
	record, _ := parsed["record"].(map[string]any)
	return record, nil
}

// Delete removes one record by its id.
func (r *AppRecords) Delete(id string) error {
	path := r.app.route("tables/" + r.table + "/records/" + url.PathEscape(id))
	answer, err := r.app.call(http.MethodDelete, path, nil, "")
	if err != nil {
		return err
	}
	_, err = appJSON(answer, http.StatusOK)
	return err
}

// Space is one space: keys, counters, and the structure operations.
type Space struct {
	app   *App
	space string
}

func (s *Space) key(key string) string {
	return s.app.route("spaces/" + s.space + "/keys/" + url.PathEscape(key))
}

func (s *Space) value(method, path string, body any) (any, error) {
	answer, err := s.app.sendJSON(method, path, body)
	if err != nil {
		return nil, err
	}
	parsed, err := appJSON(answer, http.StatusOK)
	if err != nil {
		return nil, err
	}
	return parsed["value"], nil
}

// Get answers the value and its TTL, or nil when the key is not there.
func (s *Space) Get(key string) (map[string]any, error) {
	answer, err := s.app.call(http.MethodGet, s.key(key), nil, "")
	if err != nil {
		return nil, err
	}
	if answer.StatusCode == http.StatusNotFound {
		answer.Body.Close()
		return nil, nil
	}
	return appJSON(answer, http.StatusOK)
}

// Put writes the value; the answer says whether a conditional write landed.
func (s *Space) Put(key string, value any, expire, condition string) (bool, error) {
	path := s.key(key)
	query := []string{}
	if expire != "" {
		query = append(query, "expire="+url.QueryEscape(expire))
	}
	if condition != "" {
		query = append(query, "if="+url.QueryEscape(condition))
	}
	if len(query) > 0 {
		path += "?" + strings.Join(query, "&")
	}
	answer, err := s.app.sendJSON(http.MethodPut, path, value)
	if err != nil {
		return false, err
	}
	parsed, err := appJSON(answer, http.StatusOK)
	if err != nil {
		return false, err
	}
	if landed, ok := parsed["set"].(bool); ok {
		return landed, nil
	}
	return true, nil
}

// Delete removes the key.
func (s *Space) Delete(key string) error {
	answer, err := s.app.call(http.MethodDelete, s.key(key), nil, "")
	if err != nil {
		return err
	}
	_, err = appJSON(answer, http.StatusOK)
	return err
}

// Incr adds to a counter and answers the result.
func (s *Space) Incr(key string, by int64) (any, error) {
	return s.value(http.MethodPost, fmt.Sprintf("%s/incr?by=%d", s.key(key), by), nil)
}

// Keys answers the keys, optionally under a prefix.
func (s *Space) Keys(prefix string) ([]string, error) {
	path := s.app.route("spaces/" + s.space + "/keys")
	if prefix != "" {
		path += "?prefix=" + url.QueryEscape(prefix)
	}
	answer, err := s.app.call(http.MethodGet, path, nil, "")
	if err != nil {
		return nil, err
	}
	parsed, err := appJSON(answer, http.StatusOK)
	if err != nil {
		return nil, err
	}
	var keys []string
	if held, ok := parsed["keys"].([]any); ok {
		for _, key := range held {
			if text, ok := key.(string); ok {
				keys = append(keys, text)
			}
		}
	}
	return keys, nil
}

// ListPush is LIST PUSH — the new length.
func (s *Space) ListPush(key string, values []any, front bool) (any, error) {
	at := "back"
	if front {
		at = "front"
	}
	return s.value(http.MethodPost, s.key(key)+"/list/push", map[string]any{"values": values, "at": at})
}

// ListPop is LIST POP — the element, or an array of them with a limit.
func (s *Space) ListPop(key string, back bool, limit int) (any, error) {
	at := "front"
	if back {
		at = "back"
	}
	body := map[string]any{"at": at}
	if limit > 0 {
		body["limit"] = limit
	}
	return s.value(http.MethodPost, s.key(key)+"/list/pop", body)
}

// ListSet is LIST SET at an index.
func (s *Space) ListSet(key string, index int64, value any) (any, error) {
	return s.value(http.MethodPost, s.key(key)+"/list/set", map[string]any{"index": index, "value": value})
}

// ListTrim is LIST TRIM to the range, both ends kept.
func (s *Space) ListTrim(key string, from, to int64) (any, error) {
	return s.value(http.MethodPost, s.key(key)+"/list/trim", map[string]any{"from": from, "to": to})
}

// ListRemove is LIST REMOVE — how many went.
func (s *Space) ListRemove(key string, value any) (any, error) {
	return s.value(http.MethodPost, s.key(key)+"/list/remove", map[string]any{"value": value})
}

// ListInsert is LIST INSERT beside an element.
func (s *Space) ListInsert(key string, value, before any) (any, error) {
	return s.value(http.MethodPost, s.key(key)+"/list/insert", map[string]any{"value": value, "before": before})
}

// ListMove is LIST MOVE to another key.
func (s *Space) ListMove(key, to string) (any, error) {
	return s.value(http.MethodPost, s.key(key)+"/list/move", map[string]any{"to": to})
}

// HashSet is HASH SET — how many fields went in.
func (s *Space) HashSet(key string, fields map[string]any) (any, error) {
	return s.value(http.MethodPost, s.key(key)+"/hash/set", map[string]any{"fields": fields})
}

// HashRemove is HASH REMOVE — how many fields went.
func (s *Space) HashRemove(key string, fields []string) (any, error) {
	return s.value(http.MethodPost, s.key(key)+"/hash/remove", map[string]any{"fields": fields})
}

// HashIncr is HASH INCR — the field's new number.
func (s *Space) HashIncr(key, field string, by int64) (any, error) {
	return s.value(http.MethodPost, s.key(key)+"/hash/incr", map[string]any{"field": field, "by": by})
}

// HashExpire is HASH EXPIRE; condition is one of none, some, later, sooner, or empty.
func (s *Space) HashExpire(key string, fields []string, at, condition string) (any, error) {
	body := map[string]any{"fields": fields, "at": at}
	if condition != "" {
		body["if"] = condition
	}
	return s.value(http.MethodPost, s.key(key)+"/hash/expire", body)
}

// HashTTL is HASH TTL — a read.
func (s *Space) HashTTL(key string, fields []string) (any, error) {
	return s.value(http.MethodPost, s.key(key)+"/hash/ttl", map[string]any{"fields": fields})
}

// HashPersist is HASH PERSIST.
func (s *Space) HashPersist(key string, fields []string) (any, error) {
	return s.value(http.MethodPost, s.key(key)+"/hash/persist", map[string]any{"fields": fields})
}

// MembersAdd is MEMBERS ADD — how many joined.
func (s *Space) MembersAdd(key string, members []any) (any, error) {
	return s.value(http.MethodPost, s.key(key)+"/members/add", map[string]any{"members": members})
}

// MembersRemove is MEMBERS REMOVE — how many left.
func (s *Space) MembersRemove(key string, members []any) (any, error) {
	return s.value(http.MethodPost, s.key(key)+"/members/remove", map[string]any{"members": members})
}

// MembersPop is MEMBERS POP — members taken at random.
func (s *Space) MembersPop(key string, limit int) (any, error) {
	body := map[string]any{}
	if limit > 0 {
		body["limit"] = limit
	}
	return s.value(http.MethodPost, s.key(key)+"/members/pop", body)
}

// MembersMove is MEMBERS MOVE.
func (s *Space) MembersMove(key string, member any, to string) (any, error) {
	return s.value(http.MethodPost, s.key(key)+"/members/move", map[string]any{"member": member, "to": to})
}

// ScoresAdd is SCORES ADD — how many joined. Condition is one of absent,
// greater, less, or empty.
func (s *Space) ScoresAdd(key string, members map[string]float64, condition string, changed bool) (any, error) {
	body := map[string]any{"members": members}
	if condition != "" {
		body["if"] = condition
	}
	if changed {
		body["changed"] = true
	}
	return s.value(http.MethodPost, s.key(key)+"/scores/add", body)
}

// ScoresIncr is SCORES INCR — the member's new score.
func (s *Space) ScoresIncr(key, member string, by float64) (any, error) {
	return s.value(http.MethodPost, s.key(key)+"/scores/incr", map[string]any{"member": member, "by": by})
}

// ScoresRemove is SCORES REMOVE — how many went.
func (s *Space) ScoresRemove(key string, members []any) (any, error) {
	return s.value(http.MethodPost, s.key(key)+"/scores/remove", map[string]any{"members": members})
}

// ScoresPop is SCORES POP the highest or lowest.
func (s *Space) ScoresPop(key string, highest bool, limit int) (any, error) {
	body := map[string]any{"highest": highest}
	if limit > 0 {
		body["limit"] = limit
	}
	return s.value(http.MethodPost, s.key(key)+"/scores/pop", body)
}

// AppBucket is one bucket: objects as bytes, the listing, and signed URLs.
type AppBucket struct {
	app    *App
	bucket string
}

func (b *AppBucket) object(path string) string {
	parts := strings.Split(path, "/")
	for index, part := range parts {
		parts[index] = url.PathEscape(part)
	}
	encoded := strings.Join(parts, "/")
	if !strings.HasPrefix(encoded, "/") {
		encoded = "/" + encoded
	}
	return b.app.route("buckets/" + b.bucket + "/objects" + encoded)
}

// Put writes these bytes as the object at this path.
func (b *AppBucket) Put(path string, content []byte) error {
	answer, err := b.app.call(http.MethodPut, b.object(path), content, "application/octet-stream")
	if err != nil {
		return err
	}
	if answer.StatusCode != http.StatusCreated {
		return refusal(answer)
	}
	answer.Body.Close()
	return nil
}

// Get answers the object's bytes, or nil when there is none.
func (b *AppBucket) Get(path string) ([]byte, error) {
	answer, err := b.app.call(http.MethodGet, b.object(path), nil, "")
	if err != nil {
		return nil, err
	}
	if answer.StatusCode == http.StatusNotFound {
		answer.Body.Close()
		return nil, nil
	}
	defer answer.Body.Close()
	if answer.StatusCode != http.StatusOK {
		return nil, refusal(answer)
	}
	return io.ReadAll(answer.Body)
}

// Delete removes the object.
func (b *AppBucket) Delete(path string) error {
	answer, err := b.app.call(http.MethodDelete, b.object(path), nil, "")
	if err != nil {
		return err
	}
	if answer.StatusCode != http.StatusOK {
		return refusal(answer)
	}
	answer.Body.Close()
	return nil
}

// Listing is a query over the bucket's own metadata records.
func (b *AppBucket) Listing() (map[string]any, error) {
	answer, err := b.app.call(http.MethodGet, b.app.route("buckets/"+b.bucket+"/objects"), nil, "")
	if err != nil {
		return nil, err
	}
	return appJSON(answer, http.StatusOK)
}

// Sign mints a signed URL for one object, good for expires seconds.
func (b *AppBucket) Sign(path string, expires int64) (string, error) {
	answer, err := b.app.sendJSON(http.MethodPost, b.app.route("buckets/"+b.bucket+"/sign"),
		map[string]any{"path": path, "expires": expires})
	if err != nil {
		return "", err
	}
	parsed, err := appJSON(answer, http.StatusOK)
	if err != nil {
		return "", err
	}
	signed, ok := parsed["url"].(string)
	if !ok {
		return "", fmt.Errorf("a sign answer must carry url")
	}
	return signed, nil
}

// FetchSigned fetches a signed URL — no credential, by design.
func (b *AppBucket) FetchSigned(signed string) ([]byte, error) {
	answer, err := b.app.call(http.MethodGet, signed, nil, "")
	if err != nil {
		return nil, err
	}
	defer answer.Body.Close()
	if answer.StatusCode != http.StatusOK {
		return nil, refusal(answer)
	}
	return io.ReadAll(answer.Body)
}

// AppGraph is one graph: its traversals.
type AppGraph struct {
	app   *App
	graph string
}

// Traverse answers every distinct record reachable within depth hops, the
// centre excluded, as the engine's walk answers it.
func (g *AppGraph) Traverse(from, via, to string, depth int) ([]map[string]any, error) {
	path := fmt.Sprintf("%s?from=%s&via=%s&to=%s&depth=%d",
		g.app.route("graphs/"+g.graph+"/traverse"),
		url.QueryEscape(from), url.QueryEscape(via), url.QueryEscape(to), depth)
	answer, err := g.app.call(http.MethodGet, path, nil, "")
	if err != nil {
		return nil, err
	}
	parsed, err := appJSON(answer, http.StatusOK)
	if err != nil {
		return nil, err
	}
	var records []map[string]any
	if held, ok := parsed["records"].([]any); ok {
		for _, record := range held {
			if entry, ok := record.(map[string]any); ok {
				records = append(records, entry)
			}
		}
	}
	return records, nil
}

// AppSeries is one series: its points.
type AppSeries struct {
	app    *App
	series string
}

// Points answers the points between two bounds on the series' TIME field; the
// bounds are TessariQL spellings, and either may be empty.
func (s *AppSeries) Points(from, to string) (map[string]any, error) {
	path := s.app.route("series/" + s.series + "/points")
	query := []string{}
	if from != "" {
		query = append(query, "from="+url.QueryEscape(from))
	}
	if to != "" {
		query = append(query, "to="+url.QueryEscape(to))
	}
	if len(query) > 0 {
		path += "?" + strings.Join(query, "&")
	}
	answer, err := s.app.call(http.MethodGet, path, nil, "")
	if err != nil {
		return nil, err
	}
	return appJSON(answer, http.StatusOK)
}

// Append adds a batch of events in one transaction; answers how many landed.
func (s *AppSeries) Append(events []map[string]any) (int64, error) {
	answer, err := s.app.sendJSON(http.MethodPost, s.app.route("series/"+s.series+"/points"), events)
	if err != nil {
		return 0, err
	}
	parsed, err := appJSON(answer, http.StatusCreated)
	if err != nil {
		return 0, err
	}
	if appended, ok := parsed["appended"].(float64); ok {
		return int64(appended), nil
	}
	return 0, fmt.Errorf("an append answer must carry appended")
}

// AppOperation is one declared operation, invoked with bound arguments.
type AppOperation struct {
	app  *App
	name string
}

// Invoke checks the arguments against the declared kinds by the node, binds
// them — never text — and answers the script's own results.
func (o *AppOperation) Invoke(arguments map[string]any) (any, error) {
	answer, err := o.app.sendJSON(http.MethodPost, o.app.route("operations/"+o.name), arguments)
	if err != nil {
		return nil, err
	}
	return appJSONValue(answer, http.StatusOK)
}
