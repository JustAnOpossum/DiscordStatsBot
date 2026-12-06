package main

//End-to-end tests: raw Discord gateway JSON is pushed at a fake gateway and
//answered by a fake REST API (discordmock_test.go) through the real arikawa
//state and the production event handlers. The /getstats path runs the real
//genImage/imageGen subprocess, so only Discord itself is faked.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/diamondburned/arikawa/v3/api"
	"github.com/diamondburned/arikawa/v3/discord"
	"go.mongodb.org/mongo-driver/bson"
)

//Synthetic snowflakes; every payload below is a hand-written Discord frame.
const (
	e2eUser  = "100000000000000001"
	e2eOther = "100000000000000002"
	e2eGuild = "200000000000000001"
	e2eChan  = "300000000000000001"
	e2eApp   = "400000000000000001"
)

var pngMagic = []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}

//requireImageGen gates the tests that exec the cgo renderer binary; the
//skip/fail policy is the same as the Mongo one in requireMongo.
//Build it with: cd genImage && go build -o imageGen .
func requireImageGen(t *testing.T) {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path.Join(dir, "genImage", "imageGen")); err != nil {
		msg := "genImage/imageGen is not built: cd genImage && go build -o imageGen ."
		if os.Getenv("CI") != "" || os.Getenv("TEST_MONGO_REQUIRED") != "" {
			t.Fatal(msg)
		}
		t.Skip(msg)
	}
}

//waitFor polls cond until it holds or the deadline passes; gateway events
//are dispatched on the session's loop goroutine, so effects appear
//asynchronously after a push.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("timed out waiting for " + what)
}

//e2eSetup isolates every global the handlers touch, starts the fake
//Discord and points the avatar seam at a local server.
func e2eSetup(t *testing.T) *fakeDiscord {
	t.Helper()
	requireImageGen(t)
	useMongoCollections(t)
	resetUsers()
	resetMenus()

	oldBlacklist := guildBlacklist
	oldRegistry := registry
	oldAvatar := avatarURLFor
	guildBlacklist = nil
	registry = newBotRegistry()

	//The renderer downloads this avatar; serve a local png instead of the
	//cdn.discordapp.com url arikawa would otherwise build.
	avatar := pngPayload(t)
	avatarServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/avatar.png" {
			w.Write(avatar)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	avatarURLFor = func(u discord.User) string { return avatarServer.URL + "/avatar.png?size=256" }

	//Covers resolve through the IGDB fake, which finds nothing, so the
	//renderer composites the bundled placeholder tile.
	useFakeServices(t, func(f *fakeIGDB, w http.ResponseWriter, r *http.Request) {
		respond(w, `[]`)
	})

	fd := startFakeDiscord(t)

	t.Cleanup(func() {
		for _, uid := range []string{e2eUser, e2eOther} {
			os.RemoveAll(filepath.Join(os.TempDir(), uid))
		}
		avatarURLFor = oldAvatar
		registry = oldRegistry
		guildBlacklist = oldBlacklist
		avatarServer.Close()
	})
	return fd
}

//e2ePresence renders a raw PRESENCE_UPDATE dispatch payload as Discord
//sends it.
func e2ePresence(userID string, activities string) string {
	return `{"user":{"id":"` + userID + `","username":"tester","discriminator":"0001","bot":false},"guild_id":"` + e2eGuild + `","status":"online","activities":` + activities + `}`
}

//e2eInteraction renders a raw INTERACTION_CREATE dispatch payload for a
//slash command invoked by memberID; options is the empty string or a
//prebuilt `,"options":[...]` fragment.
func e2eInteraction(command, memberID, username, options string) string {
	data := `{"id":"500000000000000001","type":1,"name":"` + command + `"` + options + `}`
	return `{"id":"600000000000000001","application_id":"` + e2eApp + `","type":2,"token":"e2e-fake-interaction-token","version":1,` +
		`"guild_id":"` + e2eGuild + `","channel_id":"` + e2eChan + `","locale":"en-US","guild_locale":"en-US",` +
		`"member":{"user":{"id":"` + memberID + `","username":"` + username + `","discriminator":"0001","avatar":"fakehash"},"roles":[],"joined_at":"2020-01-01T00:00:00.000Z"},` +
		`"data":` + data + `}`
}

//TestEndToEndPresenceThenGetStats walks the whole pipeline: a raw presence
//frame starts tracking a game, a second frame ends the session and saves
//the hours to Mongo, and a raw interaction frame makes the bot render the
//stats image with the real imageGen binary and answer over the interaction
//followup webhook.
func TestEndToEndPresenceThenGetStats(t *testing.T) {
	fd := e2eSetup(t)

	//The handshake really happened: the fake gateway saw our IDENTIFY.
	ids := fd.gw.Identifies()
	if len(ids) == 0 || ids[0].Token != fakeBotToken {
		t.Fatalf("the fake gateway never received the IDENTIFY: %+v", ids)
	}

	//1. Playing Celeste: the presence handler must start tracking it.
	fd.gw.push(t, "PRESENCE_UPDATE", e2ePresence(e2eUser, `[{"id":"e2e-act","name":"Celeste","type":0}]`))
	waitFor(t, "Celeste tracked as playing", func() bool {
		u := users.get(e2eUser)
		return u != nil && u.gameExists("Celeste")
	})

	//2. Activities cleared: stopPlaying saves the (tiny) session to the db.
	fd.gw.push(t, "PRESENCE_UPDATE", e2ePresence(e2eUser, `[]`))
	var row stat
	waitFor(t, "the gamestats row for Celeste", func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return statsCollection.FindOne(ctx, bson.M{"id": e2eUser, "game": "Celeste"}).Decode(&row) == nil
	})
	if row.Hours <= 0 || row.Hours > 1 {
		t.Errorf("saved hours = %v, want a small positive number", row.Hours)
	}

	//The first presence of an unknown user also creates default settings.
	var s setting
	if err := settingCollection.FindOne(testCtx(t), bson.M{"id": e2eUser}).Decode(&s); err != nil {
		t.Fatal("the settings document was not created: " + err.Error())
	}
	if s.GraphType != "bar" || !s.MentionForStats || s.Disable {
		t.Errorf("auto-created settings are wrong: %+v", s)
	}

	//3. /getstats from the same user.
	fd.gw.push(t, "INTERACTION_CREATE", e2eInteraction("getstats", e2eUser, "tester", ""))

	//The interaction is deferred first (whatever wire value arikawa's
	//constant marshals to, so an upgrade cannot silently change this).
	cb := fd.rest.waitForCallback(t)
	var resp struct {
		Type uint `json:"type"`
	}
	if err := json.Unmarshal([]byte(cb), &resp); err != nil {
		t.Fatalf("callback body is not valid JSON: %v (%s)", err, cb)
	}
	if want := uint(api.DeferredMessageInteractionWithSource); resp.Type != want {
		t.Errorf("initial response type = %d, want the defer type %d", resp.Type, want)
	}

	//...then answered with the caption and the rendered png.
	fu := fd.rest.waitForFollowup(t)
	var payload struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(fu.payloadJSON), &payload); err != nil {
		t.Fatalf("payload_json is not valid JSON: %v (%s)", err, fu.payloadJSON)
	}
	if want := "Here your stats! \n(Celeste)"; payload.Content != want {
		t.Errorf("followup content = %q, want %q", payload.Content, want)
	}
	if fu.fileName != "Stats.png" {
		t.Errorf("attachment name = %q, want Stats.png", fu.fileName)
	}
	if !bytes.HasPrefix(fu.fileBody, pngMagic) || len(fu.fileBody) < 1000 {
		t.Errorf("attachment is not a real rendered png (%d bytes)", len(fu.fileBody))
	}

	//Own stats must never fetch a guild member, and no call may stray.
	if got := fd.rest.memberIDs(); len(got) != 0 {
		t.Errorf("getstats should not fetch members, fetched %v", got)
	}
	if un := fd.rest.Unexpected(); len(un) > 0 {
		t.Errorf("the bot called unexpected API endpoints: %v", un)
	}
}

//TestEndToEndGetUserStatsTargetsOtherUser checks the /getuserstats option
//path: the bot resolves the named user over the (fake) REST API and renders
//that user's stats, not the invoker's.
func TestEndToEndGetUserStatsTargetsOtherUser(t *testing.T) {
	fd := e2eSetup(t)

	ctx := testCtx(t)
	if _, err := statsCollection.InsertOne(ctx, stat{ID: e2eOther, Game: "Dwarf Fortress", Hours: 117}); err != nil {
		t.Fatal(err)
	}
	if _, err := settingCollection.InsertOne(ctx, setting{ID: e2eOther, GraphType: "bar", MentionForStats: true}); err != nil {
		t.Fatal(err)
	}
	fd.rest.setMember(`{"user":{"id":"` + e2eOther + `","username":"other tester","discriminator":"0002","avatar":"fakehash"},"roles":[],"joined_at":"2020-01-01T00:00:00.000Z"}`)

	options := `,"options":[{"type":6,"name":"user","value":"` + e2eOther + `"}]`
	fd.gw.push(t, "INTERACTION_CREATE", e2eInteraction("getuserstats", e2eUser, "tester", options))

	fd.rest.waitForCallback(t)
	fu := fd.rest.waitForFollowup(t)

	var payload struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(fu.payloadJSON), &payload); err != nil {
		t.Fatalf("payload_json is not valid JSON: %v (%s)", err, fu.payloadJSON)
	}
	if !strings.Contains(payload.Content, "Dwarf Fortress") {
		t.Errorf("the caption should list the target user's game, got %q", payload.Content)
	}
	if got := fd.rest.memberIDs(); len(got) != 1 || got[0] != e2eOther {
		t.Errorf("the bot should fetch exactly the target member, got %v", got)
	}
	if un := fd.rest.Unexpected(); len(un) > 0 {
		t.Errorf("the bot called unexpected API endpoints: %v", un)
	}
}
