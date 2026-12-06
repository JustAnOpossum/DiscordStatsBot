package main

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"image/png"
	"io/ioutil"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.mongodb.org/mongo-driver/mongo/readpref"
)

// The helpers build image payloads at runtime so the tests carry no binary
// fixtures and never reach a network.

func pngPayload(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func jpegPayload(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 4)), nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

//requireMongo returns a connected client or skips the test when no local
//database is running, so go test passes on a bare machine while the dev
//compose stack (which runs mongo) still gets full coverage. 127.0.0.1 is
//spelled out because the old driver does not fall back when localhost
//resolves to IPv6 first and the port is bound IPv4-only. In CI (or with
//TEST_MONGO_REQUIRED set) a missing database fails the build instead of
//skipping, so database coverage cannot silently disappear.
func requireMongo(t *testing.T) *mongo.Client {
	t.Helper()
	uri := os.Getenv("DB_STRING")
	if uri == "" {
		uri = "mongodb://127.0.0.1:27017"
	}
	required := os.Getenv("CI") != "" || os.Getenv("TEST_MONGO_REQUIRED") != ""
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		msg := "could not reach " + uri + ": " + err.Error()
		if required {
			t.Fatal(msg)
		}
		t.Skip(msg)
	}
	if err := client.Ping(ctx, readpref.Primary()); err != nil {
		client.Disconnect(context.Background())
		msg := "mongodb not running at " + uri + ": podman run -d -p 27017:27017 docker.io/library/mongo:6.0"
		if required {
			t.Fatal(msg + " (" + err.Error() + ")")
		}
		t.Skip(msg)
	}
	return client
}

//useMongoCollections points the three global collections at a database named
//after the running test and drops that database when the test finishes, so
//database-backed tests cannot leak state into each other through the globals.
//The database is also dropped up front: a run killed mid-test (ctrl-c, panic)
//skips cleanup, and the orphan must not seed the next run.
func useMongoCollections(t *testing.T) {
	t.Helper()
	client := requireMongo(t)
	name := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := client.Database(name).Drop(ctx); err != nil {
		t.Fatalf("could not clear test database %s: %v", name, err)
	}
	statsCollection = client.Database(name).Collection("gamestats")
	iconCollection = client.Database(name).Collection("gameicons")
	settingCollection = client.Database(name).Collection("settings")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := client.Database(name).Drop(ctx); err != nil {
			t.Errorf("could not drop test database %s: %v", name, err)
		}
		client.Disconnect(context.Background())
	})
}

//testCtx returns a context bounded for database work, cancelled with the test.
func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

//repoStaticDir is the checked-in Static assets dir; setup() and
//savePlaceholderIcon read the placeholder icon from it.
func repoStaticDir(t *testing.T) string {
	t.Helper()
	currentDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return path.Join(currentDir, "genImage", "Static")
}

//iconErrorBytes reads the bundled placeholder so tests can assert a tile got
//the placeholder instead of a download.
func iconErrorBytes(t *testing.T) []byte {
	t.Helper()
	data, err := ioutil.ReadFile(path.Join(repoStaticDir(t), "iconError.png"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

//newTestImage builds an imageGenerate rooted in a temp dir. The profileURL is
//never fetched by setup() (it is only written into the data file), so the
//tests keep it a non-routable port to fail fast if that ever changes.
func newTestImage(t *testing.T, userID, name string) imageGenerate {
	t.Helper()
	return imageGenerate{
		dir:        path.Join(t.TempDir(), "img"),
		staticDir:  repoStaticDir(t),
		profileURL: "http://127.0.0.1:1/avatar.png",
		userID:     userID,
		name:       name,
	}
}

func TestHashBytes(t *testing.T) {
	// sha1 of "test-data" in base64 url encoding, precomputed.
	if got := hashBytes([]byte("test-data")); got != "cRXpiQ9bXMaRS9-jt8AR2xza_ts=" {
		t.Error("Hash was not correct, hash was " + got)
	}
}

func TestTestImg(t *testing.T) {
	if !testImg(pngPayload(t)) {
		t.Error("testImg rejected a valid png")
	}
	if !testImg(jpegPayload(t)) {
		t.Error("testImg rejected a valid jpeg")
	}
	if testImg([]byte("<html><body>not an image</body></html>")) {
		t.Error("testImg accepted an html payload as an image")
	}
	if testImg(nil) {
		t.Error("testImg accepted an empty payload as an image")
	}
}

func TestNormalizeURL(t *testing.T) {
	if got := normalizeURL("//images.igdb.com/x.png"); got != "https://images.igdb.com/x.png" {
		t.Error("protocol relative url was not normalized, got " + got)
	}
	if got := normalizeURL("https://example.com/x.png"); got != "https://example.com/x.png" {
		t.Error("absolute url was changed, got " + got)
	}
}

//probeStub is a getImage probe that validates a fixed url set and records the
//urls it was asked about, so tests can assert the choice and that probing
//stopped as early as the code promises.
type probeStub struct {
	valid  map[string]bool
	probed []string
}

func newProbe(urls ...string) *probeStub {
	p := &probeStub{valid: make(map[string]bool)}
	for _, u := range urls {
		p.valid[u] = true
	}
	return p
}

func (p *probeStub) probe(URL string) bool {
	p.probed = append(p.probed, URL)
	return p.valid[URL]
}

func TestGetImgWithImg(t *testing.T) {
	//No name match: the first cover that passes the probe is used, and its
	//protocol relative url comes back normalized.
	mockGames := []igdbGame{
		{Name: "some other game", Cover: igdbCover{URL: "//test.local/a.png"}},
	}
	URL := getImage(mockGames, "game1", newProbe("https://test.local/a.png").probe)
	if URL != "https://test.local/a.png" {
		t.Errorf("Test image failed, URL was %s", URL)
	}
}

func TestGetImgWithExactName(t *testing.T) {
	mockGames := []igdbGame{
		{Name: "some other game", Cover: igdbCover{URL: "//test.local/a.png"}},
		{Name: "wanted game", Cover: igdbCover{URL: "//test.local/b.png"}},
		{Name: "never probed", Cover: igdbCover{URL: "//test.local/c.png"}},
	}
	probe := newProbe("https://test.local/a.png", "https://test.local/b.png", "https://test.local/c.png")
	URL := getImage(mockGames, "wanted game", probe.probe)
	if URL != "https://test.local/b.png" {
		t.Errorf("exact name did not win, URL was %s", URL)
	}
	if len(probe.probed) != 2 || probe.probed[1] != "https://test.local/b.png" {
		t.Errorf("probing should stop at the exact match, probed %v", probe.probed)
	}
}

func TestGetImgExactMatchIgnoresCase(t *testing.T) {
	//getImage matches names with EqualFold, so IGDB's capitalisation must not
	//demote the exact game to the fallback pool.
	mockGames := []igdbGame{
		{Name: "Other Game", Cover: igdbCover{URL: "//test.local/a.png"}},
		{Name: "Wanted Game", Cover: igdbCover{URL: "//test.local/b.png"}},
	}
	if URL := getImage(mockGames, "wanted game", newProbe("https://test.local/a.png", "https://test.local/b.png").probe); URL != "https://test.local/b.png" {
		t.Errorf("case-insensitive exact match did not win, URL was %s", URL)
	}
}

func TestGetImgWithDeadProbe(t *testing.T) {
	//Every candidate fails the probe: getImage reports nothing, which the
	//caller turns into the placeholder icon.
	mockGames := []igdbGame{
		{Name: "game1", Cover: igdbCover{URL: "//test.local/a.png"}},
		{Name: "game2", Cover: igdbCover{URL: "//test.local/b.png"}},
	}
	if URL := getImage(mockGames, "wanted", newProbe().probe); URL != "" {
		t.Errorf("dead covers should yield no url, got %s", URL)
	}
}

func TestGetImgSkipsCoverlessGames(t *testing.T) {
	//The exact name has no cover, so it must not stop the scan or be probed.
	mockGames := []igdbGame{
		{Name: "wanted", Cover: igdbCover{}},
		{Name: "some other game", Cover: igdbCover{URL: "//test.local/a.png"}},
	}
	probe := newProbe("https://test.local/a.png")
	if URL := getImage(mockGames, "wanted", probe.probe); URL != "https://test.local/a.png" {
		t.Errorf("URL was %s", URL)
	}
	if len(probe.probed) != 1 {
		t.Errorf("coverless game should not be probed, probed %v", probe.probed)
	}
}

func TestGetImgWithNo(t *testing.T) {
	mockGames := []igdbGame{}
	URL := getImage(mockGames, "game1", newProbe().probe)
	if URL != "" {
		t.Errorf("Test image failed, URL was %s", URL)
	}
}

func TestDownload(t *testing.T) {
	want := pngPayload(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/icon.png" {
			w.Write(want)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	got, err := download(server.URL + "/icon.png")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Error("downloaded bytes do not match the served ones")
	}
	if _, err := download(server.URL + "/missing.png"); err == nil {
		t.Error("a non-200 answer should be an error")
	}
	//Nothing listens on port 1 on localhost: the request must fail fast.
	if _, err := download("http://127.0.0.1:1/icon.png"); err == nil {
		t.Error("an unreachable host should be an error")
	}
}

func TestTestImgURL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/image.png":
			w.Write(pngPayload(t))
		case "/notimage.png":
			w.Write([]byte("this is not an image"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	if !testImgURL(server.URL + "/image.png") {
		t.Error("a served image should pass the probe")
	}
	if testImgURL(server.URL + "/notimage.png") {
		t.Error("a non-image body should fail the probe")
	}
	if testImgURL(server.URL + "/missing.png") {
		t.Error("a 404 should fail the probe")
	}
}

func TestSavePlaceholderIcon(t *testing.T) {
	want := iconErrorBytes(t)
	img := &imageGenerate{staticDir: repoStaticDir(t)}
	dir := t.TempDir()
	if err := os.Mkdir(path.Join(dir, "game1"), 0744); err != nil {
		t.Fatal(err)
	}
	if err := img.savePlaceholderIcon(dir, "game1"); err != nil {
		t.Fatal(err)
	}
	saved, err := ioutil.ReadFile(path.Join(dir, "game1", "icon"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(saved, want) {
		t.Error("placeholder file does not match the bundled iconError.png")
	}
}

func TestImageSetup(t *testing.T) {
	useMongoCollections(t)

	//The cached icon lives on a local test server and the seeded hash matches
	//its bytes, so setup() exercises the cache-hit path without IGDB.
	iconBytes := pngPayload(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/icon.png" {
			w.Write(iconBytes)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	image := newTestImage(t, "123", "test")
	ctx := testCtx(t)

	if _, err := statsCollection.InsertOne(ctx, stat{ID: "123", Game: "game1", Hours: 1, Ignore: false}); err != nil {
		t.Fatal("Error inserting stat " + err.Error())
	}
	if _, err := iconCollection.InsertOne(ctx, icon{Name: "game1", URL: server.URL + "/icon.png", Hash: hashBytes(iconBytes)}); err != nil {
		t.Fatal("Error inserting icon " + err.Error())
	}

	if _, err := image.setup(); err != nil {
		t.Fatal("Error setting up image " + err.Error())
	}

	for _, f := range []string{"data", path.Join("game1", "hours"), path.Join("game1", "icon")} {
		if _, err := os.Stat(path.Join(image.dir, f)); err != nil {
			t.Error("Error reading " + f + " " + err.Error())
		}
	}
	//The saved icon must be the served bytes, not the placeholder.
	saved, err := ioutil.ReadFile(path.Join(image.dir, "game1", "icon"))
	if err != nil || !bytes.Equal(saved, iconBytes) {
		t.Error("icon file does not match the served cover")
	}
}

func TestSetupCachedIconDownloadFailsKeepsDocAndUsesPlaceholder(t *testing.T) {
	useMongoCollections(t)

	//The cached document points at this server, which answers nothing.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	ctx := testCtx(t)
	if _, err := statsCollection.InsertOne(ctx, stat{ID: "123", Game: "game1", Hours: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := iconCollection.InsertOne(ctx, icon{Name: "game1", URL: server.URL + "/icon.png", Hash: "deadbeef"}); err != nil {
		t.Fatal(err)
	}

	image := newTestImage(t, "123", "test")
	if _, err := image.setup(); err != nil {
		t.Fatal(err)
	}

	saved, err := ioutil.ReadFile(path.Join(image.dir, "game1", "icon"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(saved, iconErrorBytes(t)) {
		t.Error("failed download should fall back to the placeholder icon")
	}
	//A transient download failure must keep the cached document so the next
	//request retries the real cover.
	n, err := iconCollection.CountDocuments(ctx, bson.M{"name": "game1"})
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("cached icon document was dropped on a transient failure (%d docs)", n)
	}
}

func TestSetupCachedIconHashMismatchResearched(t *testing.T) {
	useMongoCollections(t)

	cached := pngPayload(t)
	fresh := jpegPayload(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/icon.png" {
			//The cached url is alive but now serves different bytes.
			w.Write(fresh)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	f := useFakeServices(t, func(f *fakeIGDB, w http.ResponseWriter, r *http.Request) {
		respond(w, `[{"name":"game1","cover":{"url":"`+server.URL+`/icon.png"}}]`)
	})

	ctx := testCtx(t)
	if _, err := statsCollection.InsertOne(ctx, stat{ID: "123", Game: "game1", Hours: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := iconCollection.InsertOne(ctx, icon{Name: "game1", URL: server.URL + "/icon.png", Hash: hashBytes(cached)}); err != nil {
		t.Fatal(err)
	}

	image := newTestImage(t, "123", "test")
	if _, err := image.setup(); err != nil {
		t.Fatal(err)
	}

	//The tile holds the fresh bytes, and the document was replaced with one
	//hashed from them.
	saved, err := ioutil.ReadFile(path.Join(image.dir, "game1", "icon"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(saved, fresh) {
		t.Error("icon file does not match the bytes now served")
	}
	var doc icon
	if err := iconCollection.FindOne(ctx, bson.M{"name": "game1"}).Decode(&doc); err != nil {
		t.Fatal("icon document was not reinserted: " + err.Error())
	}
	if doc.Hash != hashBytes(fresh) {
		t.Error("reinserted icon document has a stale hash: " + doc.Hash)
	}
	if len(f.Queries) == 0 {
		t.Fatal("a hash mismatch should re-search IGDB")
	}
	if !strings.Contains(f.Queries[0], "game1") {
		t.Errorf("re-search should ask about the game, first query: %s", f.Queries[0])
	}
}

func TestSetupMissingIconUsesPlaceholderAndCachesNothing(t *testing.T) {
	useMongoCollections(t)
	useFakeServices(t, func(f *fakeIGDB, w http.ResponseWriter, r *http.Request) {
		respond(w, `[]`)
	})

	ctx := testCtx(t)
	if _, err := statsCollection.InsertOne(ctx, stat{ID: "123", Game: "game1", Hours: 1}); err != nil {
		t.Fatal(err)
	}

	image := newTestImage(t, "123", "test")
	if _, err := image.setup(); err != nil {
		t.Fatal(err)
	}

	saved, err := ioutil.ReadFile(path.Join(image.dir, "game1", "icon"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(saved, iconErrorBytes(t)) {
		t.Error("a game with no IGDB cover should get the placeholder icon")
	}
	//Nothing bad may be cached: the next request must retry the real lookup.
	n, err := iconCollection.CountDocuments(ctx, bson.M{})
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("placeholder outcome was cached as an icon document (%d docs)", n)
	}
}

func TestSetupAggregatesTotalsAndExcludesIgnoredFromTopFive(t *testing.T) {
	useMongoCollections(t)
	useFakeServices(t, func(f *fakeIGDB, w http.ResponseWriter, r *http.Request) {
		respond(w, `[]`)
	})

	ctx := testCtx(t)
	stats := []stat{
		{ID: "u1", Game: "A", Hours: 5},
		{ID: "u1", Game: "B", Hours: 2},
		{ID: "u1", Game: "C", Hours: 1},
		{ID: "u1", Game: "Ignored", Hours: 10, Ignore: true},
	}
	for _, s := range stats {
		if _, err := statsCollection.InsertOne(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := settingCollection.InsertOne(ctx, setting{ID: "u1", GraphType: "pie", MentionForStats: true}); err != nil {
		t.Fatal(err)
	}

	image := newTestImage(t, "u1", "Tester")
	top5, err := image.setup()
	if err != nil {
		t.Fatal(err)
	}
	//Only the three visible games, sorted by hours descending.
	if top5 != "A\nB\nC\n" {
		t.Errorf("top5 should exclude ignored games and sort by hours, got %q", top5)
	}
	if _, err := os.Stat(path.Join(image.dir, "Ignored")); !os.IsNotExist(err) {
		t.Error("ignored game should not get a game dir")
	}

	data, err := ioutil.ReadFile(path.Join(image.dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(data), "\n")
	if len(lines) < 8 {
		t.Fatalf("unexpected data file: %q", string(data))
	}
	//These two lines pin the current behaviour that the headline totals
	//include ignored games; if that is ever changed deliberately, update
	//them to 8 and 3 together.
	if lines[0] != "18" || lines[1] != "4" {
		t.Errorf("total hours/games = %q/%q, want 18/4 (totals include ignored games)", lines[0], lines[1])
	}
	if lines[2] != "Tester" {
		t.Errorf("name line = %q", lines[2])
	}
	if lines[3] != "pie" {
		t.Errorf("graph type line = %q, want the user's configured pie", lines[3])
	}
	if lines[4] != "http://127.0.0.1:1/avatar.png" {
		t.Errorf("profile url line = %q", lines[4])
	}
	if strings.Join(lines[5:8], "\n") != "A\nB\nC" {
		t.Errorf("data file top5 lines = %q", lines[5:8])
	}
	if hours, err := ioutil.ReadFile(path.Join(image.dir, "A", "hours")); err != nil || string(hours) != "5" {
		t.Errorf("hours file for A = %q, err %v", string(hours), err)
	}
}

func TestSetupTopFiveIsLimitedAndSortedDescending(t *testing.T) {
	useMongoCollections(t)
	useFakeServices(t, func(f *fakeIGDB, w http.ResponseWriter, r *http.Request) {
		respond(w, `[]`)
	})

	ctx := testCtx(t)
	for i := 1; i <= 6; i++ {
		if _, err := statsCollection.InsertOne(ctx, stat{ID: "u1", Game: "g" + string(rune('0'+i)), Hours: float64(i)}); err != nil {
			t.Fatal(err)
		}
	}

	image := newTestImage(t, "u1", "test")
	top5, err := image.setup()
	if err != nil {
		t.Fatal(err)
	}
	want := "g6\ng5\ng4\ng3\ng2\n"
	if top5 != want {
		t.Errorf("top5 = %q, want %q", top5, want)
	}
	if _, err := os.Stat(path.Join(image.dir, "g1")); !os.IsNotExist(err) {
		t.Error("the 6th game should not appear when more than five are tracked")
	}
}

func TestSetupReplacesSlashInGameNames(t *testing.T) {
	useMongoCollections(t)
	f := useFakeServices(t, func(f *fakeIGDB, w http.ResponseWriter, r *http.Request) {
		respond(w, `[]`)
	})

	ctx := testCtx(t)
	if _, err := statsCollection.InsertOne(ctx, stat{ID: "u1", Game: "Sub/Naut", Hours: 1}); err != nil {
		t.Fatal(err)
	}

	image := newTestImage(t, "u1", "test")
	top5, err := image.setup()
	if err != nil {
		t.Fatal(err)
	}
	//A / in the name would otherwise be read as a path separator.
	if top5 != "Sub Naut\n" {
		t.Errorf("top5 = %q, want the slash replaced", top5)
	}
	if _, err := os.Stat(path.Join(image.dir, "Sub Naut", "hours")); err != nil {
		t.Error("game dir should use the sanitised name: " + err.Error())
	}
	if len(f.Queries) == 0 || !strings.Contains(f.Queries[0], "Sub Naut") {
		t.Errorf("IGDB search should use the sanitised name, queries: %v", f.Queries)
	}
}

func TestGetAndSaveImgCachesAndWritesIcon(t *testing.T) {
	useMongoCollections(t)
	iconBytes := pngPayload(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/icon.png" {
			w.Write(iconBytes)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	useFakeServices(t, func(f *fakeIGDB, w http.ResponseWriter, r *http.Request) {
		respond(w, `[{"name":"game1","cover":{"url":"`+server.URL+`/icon.png"}}]`)
	})

	img := &imageGenerate{staticDir: repoStaticDir(t)}
	dir := t.TempDir()
	if err := os.Mkdir(path.Join(dir, "game1"), 0744); err != nil {
		t.Fatal(err)
	}
	if err := img.getAndSaveImg(testCtx(t), "game1", dir); err != nil {
		t.Fatal(err)
	}

	saved, err := ioutil.ReadFile(path.Join(dir, "game1", "icon"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(saved, iconBytes) {
		t.Error("saved icon does not match the served bytes")
	}
	var doc icon
	if err := iconCollection.FindOne(testCtx(t), bson.M{"name": "game1"}).Decode(&doc); err != nil {
		t.Fatal("successful cover must be cached: " + err.Error())
	}
	if doc.Hash != hashBytes(iconBytes) || doc.URL != server.URL+"/icon.png" {
		t.Errorf("cached icon doc is wrong: %+v", doc)
	}
}

func TestGetAndSaveImgSearchFailureUsesPlaceholder(t *testing.T) {
	useMongoCollections(t)
	useFakeServices(t, func(f *fakeIGDB, w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	img := &imageGenerate{staticDir: repoStaticDir(t)}
	dir := t.TempDir()
	if err := os.Mkdir(path.Join(dir, "game1"), 0744); err != nil {
		t.Fatal(err)
	}
	//A failed IGDB search is logged and degraded, not returned as an error.
	if err := img.getAndSaveImg(testCtx(t), "game1", dir); err != nil {
		t.Fatal(err)
	}

	saved, err := ioutil.ReadFile(path.Join(dir, "game1", "icon"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(saved, iconErrorBytes(t)) {
		t.Error("a failed search should fall back to the placeholder icon")
	}
	n, err := iconCollection.CountDocuments(testCtx(t), bson.M{})
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("nothing should be cached on a failed search (%d docs)", n)
	}
}

func TestGetAndSaveImgDownloadFailureUsesPlaceholder(t *testing.T) {
	useMongoCollections(t)

	//Serves a decodable image to getImage's probe, then fails the real
	//download, separating "the url looked good" from "the bytes arrived".
	probes := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probes++
		if probes == 1 {
			w.Write(pngPayload(t))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	useFakeServices(t, func(f *fakeIGDB, w http.ResponseWriter, r *http.Request) {
		respond(w, `[{"name":"game1","cover":{"url":"`+server.URL+`/icon.png"}}]`)
	})

	img := &imageGenerate{staticDir: repoStaticDir(t)}
	dir := t.TempDir()
	if err := os.Mkdir(path.Join(dir, "game1"), 0744); err != nil {
		t.Fatal(err)
	}
	if err := img.getAndSaveImg(testCtx(t), "game1", dir); err != nil {
		t.Fatal(err)
	}

	saved, err := ioutil.ReadFile(path.Join(dir, "game1", "icon"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(saved, iconErrorBytes(t)) {
		t.Error("a failed cover download should fall back to the placeholder icon")
	}
	n, err := iconCollection.CountDocuments(testCtx(t), bson.M{})
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("only a fully downloaded cover may be cached (%d docs)", n)
	}
}

func TestCleanupRemovesDir(t *testing.T) {
	image := newTestImage(t, "123", "test")
	if err := os.Mkdir(image.dir, 0744); err != nil {
		t.Fatal(err)
	}
	if err := ioutil.WriteFile(path.Join(image.dir, "data"), []byte("x"), 0744); err != nil {
		t.Fatal(err)
	}
	image.cleanup()
	if _, err := os.Stat(image.dir); !os.IsNotExist(err) {
		t.Error("cleanup did not remove the working dir")
	}
}
