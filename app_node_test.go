package tessaridb

import (
	"bytes"
	"os"
	"testing"
)

// The app surface (ADR-0149) through the client's wrappers, against a closed
// node — the app surface's whole story is credentials, so the store must have
// a user and the credentials must own it.
//
//	TESSARIDB_TEST_HTTP_CLOSED=127.0.0.1:47918 TESSARIDB_TEST_USER=corpus \
//	TESSARIDB_TEST_PASSWORD=… go test -run AppSurface ./...

const appSchema = "DEFINE NAMESPACE IF NOT EXISTS goapp; USE NAMESPACE goapp;" +
	" DEFINE DATABASE IF NOT EXISTS shop; USE DATABASE shop;" +
	" DEFINE COLLECTION IF NOT EXISTS orders;" +
	" DEFINE GRAPH IF NOT EXISTS social;" +
	" DEFINE EDGE IF NOT EXISTS follows IN social FROM social TO social;" +
	" DEFINE BUCKET IF NOT EXISTS media;" +
	" DEFINE SPACE IF NOT EXISTS cache;"

func appPrepared(t *testing.T) *App {
	t.Helper()
	address := os.Getenv("TESSARIDB_TEST_HTTP_CLOSED")
	if address == "" {
		t.Skip("set TESSARIDB_TEST_HTTP_CLOSED=<host:port> for the app-surface tests")
	}
	user := os.Getenv("TESSARIDB_TEST_USER")
	password := os.Getenv("TESSARIDB_TEST_PASSWORD")
	owner := NewHTTPClient(address, &Credentials{User: user, Password: password})
	if _, err := owner.Script(appSchema); err != nil {
		t.Fatalf("schema: %v", err)
	}
	if _, err := owner.Script(
		"USE NAMESPACE goapp; USE DATABASE shop;" +
			" DELETE FROM orders WHERE true LIMIT ALL;" +
			" UPSERT social:1 = { name: 'ada' }; UPSERT social:2 = { name: 'bob' };" +
			" RELATE social:1->follows->social:2 = {};",
	); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	app := NewHTTPClient(address, nil).App("goapp", "shop")
	if err := app.Signin(user, password); err != nil {
		t.Fatalf("signin: %v", err)
	}
	return app
}

func TestAppSurfaceRecords(t *testing.T) {
	app := appPrepared(t)
	orders, err := app.Records("orders")
	if err != nil {
		t.Fatal(err)
	}
	created, err := orders.Create(map[string]any{"total": 10, "tenant": "a"})
	if err != nil {
		t.Fatal(err)
	}
	if created["total"] != float64(10) {
		t.Fatalf("created: %v", created)
	}
	filtered, err := orders.Filter("total", "gte", 5)
	if err != nil {
		t.Fatal(err)
	}
	page, err := filtered.Order("total.desc").Limit(10).List()
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Records) != 1 {
		t.Fatalf("page: %v", page.Records)
	}
	// A value that would be syntax anywhere else is one bound string.
	hostile, err := orders.Filter("tenant", "eq", "a'; DROP TABLE orders; --")
	if err != nil {
		t.Fatal(err)
	}
	empty, err := hostile.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(empty.Records) != 0 {
		t.Fatalf("the hostile value matched: %v", empty.Records)
	}
}

func TestAppSurfaceSpaces(t *testing.T) {
	app := appPrepared(t)
	cache, err := app.Space("cache")
	if err != nil {
		t.Fatal(err)
	}
	landed, err := cache.Put("greeting", "hello", "", "")
	if err != nil || !landed {
		t.Fatalf("put: %v %v", landed, err)
	}
	held, err := cache.Get("greeting")
	if err != nil || held["value"] != "hello" {
		t.Fatalf("get: %v %v", held, err)
	}
	if _, err := cache.ListPush("jobs-go", []any{"a", "b"}, false); err != nil {
		t.Fatal(err)
	}
	added, err := cache.ScoresAdd("top-go", map[string]float64{"ada": 10}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	_ = added
	missing, err := cache.Get("nothing")
	if err != nil || missing != nil {
		t.Fatalf("a missing key is nil, nil: %v %v", missing, err)
	}
}

func TestAppSurfaceBucketAndGraph(t *testing.T) {
	app := appPrepared(t)
	media, err := app.Bucket("media")
	if err != nil {
		t.Fatal(err)
	}
	content := []byte{0x89, 0x00, 0xFF}
	if err := media.Put("/a.bin", content); err != nil {
		t.Fatal(err)
	}
	read, err := media.Get("/a.bin")
	if err != nil || !bytes.Equal(read, content) {
		t.Fatalf("get: %v %v", read, err)
	}
	signed, err := media.Sign("/a.bin", 600)
	if err != nil {
		t.Fatal(err)
	}
	fetched, err := media.FetchSigned(signed)
	if err != nil || !bytes.Equal(fetched, content) {
		t.Fatalf("fetch signed: %v %v", fetched, err)
	}

	graph, err := app.Graph("social")
	if err != nil {
		t.Fatal(err)
	}
	reached, err := graph.Traverse("social:1", "follows", "social", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(reached) != 1 || reached[0]["name"] != "bob" {
		t.Fatalf("traverse: %v", reached)
	}

	described, err := app.Describe()
	if err != nil {
		t.Fatal(err)
	}
	if described["database"] != "goapp.shop" {
		t.Fatalf("describe: %v", described)
	}
}

func TestAppSurfaceSignoutEndsTheFamily(t *testing.T) {
	app := appPrepared(t)
	if err := app.Signout(); err != nil {
		t.Fatal(err)
	}
	orders, err := app.Records("orders")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := orders.List(); err == nil {
		t.Fatal("a signed-out token still served")
	}
}
