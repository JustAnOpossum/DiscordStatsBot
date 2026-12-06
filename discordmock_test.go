package main

// Protocol-level fakes for the Discord API, used by the end-to-end tests in
// e2e_test.go. A WebSocket server speaks the gateway protocol (HELLO,
// IDENTIFY, DISPATCH frames) and an HTTP server stands in for the REST API.
// The real arikawa session/state and the bot's production handlers run on
// top of them, so events only ever reach the handlers as raw Discord JSON,
// exactly like a live connection. Nothing here talks to discord.com: the
// gateway URL is pointed at the local socket before Open and the API
// client's http driver is swapped for a redirector to the fake REST server.

import (
	"context"
	"encoding/json"
	"fmt"
	"io/ioutil"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/diamondburned/arikawa/v3/gateway"
	"github.com/diamondburned/arikawa/v3/session"
	"github.com/diamondburned/arikawa/v3/state"
	"github.com/diamondburned/arikawa/v3/state/store/defaultstore"
	"github.com/diamondburned/arikawa/v3/utils/handler"
	"github.com/diamondburned/arikawa/v3/utils/httputil/httpdriver"
	"github.com/gorilla/websocket"
)

const fakeBotToken = "Bot fake-e2e-token-never-a-real-secret"

// Gateway opcodes (Discord developer docs).
const (
	opDispatch  = 0
	opHeartbeat = 1
	opIdentify  = 2
	opHello     = 10
	opHeartAck  = 11
)

//dispatchFrame is a gateway DISPATCH waiting to be pushed at the connected
//session; d is the raw JSON for the frame's payload.
type dispatchFrame struct {
	name string
	d    string
}

func frame(seq int, name string, d string) string {
	return fmt.Sprintf(`{"op":%d,"s":%d,"t":%q,"d":%s}`, opDispatch, seq, name, d)
}

//gatewayFrame is any frame received from the connected session.
type gatewayFrame struct {
	Op int             `json:"op"`
	D  json.RawMessage `json:"d"`
}

type identifyFrame struct {
	Token   string `json:"token"`
	Intents int    `json:"intents"`
}

//readyPayload is the READY dispatch the fake gateway answers IDENTIFY with:
//a bot user and no guilds, so state starts empty.
const readyPayload = `{"v":9,"user":{"id":"990000000000000001","username":"statsbot-fake","discriminator":"0001","bot":true},"guilds":[],"private_channels":[],"session_id":"fake-session","resume_gateway_url":"ws://127.0.0.1:1"}`

//fakeGateway is a single-shape Discord gateway: it serves HELLO, accepts one
//IDENTIFY, answers READY, then pushes queued DISPATCH frames in order.
type fakeGateway struct {
	srv      *http.Server
	listener net.Listener

	mu         sync.Mutex
	conn       *websocket.Conn
	identifies []identifyFrame

	events   chan dispatchFrame
	shutdown chan struct{}
}

func newFakeGateway(t *testing.T) *fakeGateway {
	t.Helper()
	g := &fakeGateway{
		events:   make(chan dispatchFrame, 16),
		shutdown: make(chan struct{}),
	}
	g.srv = &http.Server{Handler: http.HandlerFunc(g.serveWS)}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g.listener = ln
	go g.srv.Serve(ln)
	t.Cleanup(g.Close)
	return g
}

func (g *fakeGateway) Close() {
	select {
	case <-g.shutdown:
	default:
		close(g.shutdown)
	}
	g.mu.Lock()
	if g.conn != nil {
		g.conn.Close()
	}
	g.mu.Unlock()
	g.srv.Close()
}

var wsUpgrader = websocket.Upgrader{
	CheckOrigin: func(*http.Request) bool { return true },
}

func (g *fakeGateway) serveWS(w http.ResponseWriter, r *http.Request) {
	conn, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}

	g.mu.Lock()
	if g.conn != nil {
		g.conn.Close() //a reconnect replaces the old socket
	}
	g.conn = conn
	g.mu.Unlock()

	defer func() {
		conn.Close()
		g.mu.Lock()
		if g.conn == conn {
			g.conn = nil
		}
		g.mu.Unlock()
	}()

	//HELLO with a huge heartbeat interval: the session under test should
	//never have to beat inside the test window, but beats get acked anyway.
	g.write(conn, fmt.Sprintf(`{"op":%d,"d":{"heartbeat_interval":45000}}`, opHello))

	reads := make(chan gatewayFrame, 8)
	go func() {
		defer close(reads)
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var f gatewayFrame
			if json.Unmarshal(data, &f) != nil {
				continue
			}
			reads <- f
		}
	}()

	seq := 0
	for {
		select {
		case <-g.shutdown:
			conn.WriteMessage(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
			return

		case f, ok := <-reads:
			if !ok {
				return //the session hung up
			}
			switch f.Op {
			case opIdentify:
				var id identifyFrame
				if json.Unmarshal(f.D, &id) == nil {
					g.mu.Lock()
					g.identifies = append(g.identifies, id)
					g.mu.Unlock()
				}
				seq++
				g.write(conn, frame(seq, "READY", readyPayload))
			case opHeartbeat:
				g.write(conn, fmt.Sprintf(`{"op":%d}`, opHeartAck))
			}

		case ev := <-g.events:
			seq++
			g.write(conn, frame(seq, ev.name, ev.d))
		}
	}
}

func (g *fakeGateway) write(conn *websocket.Conn, msg string) {
	conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if conn.WriteMessage(websocket.TextMessage, []byte(msg)) != nil {
		conn.Close()
	}
}

//push queues a raw DISPATCH frame for the live connection. A test pushing
//while no session is connected fails instead of black-holing the frame.
func (g *fakeGateway) push(t *testing.T, name string, d string) {
	t.Helper()
	select {
	case g.events <- dispatchFrame{name: name, d: d}:
	case <-time.After(5 * time.Second):
		t.Fatal("no live gateway connection to push " + name)
	}
}

func (g *fakeGateway) Identifies() []identifyFrame {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]identifyFrame, len(g.identifies))
	copy(out, g.identifies)
	return out
}

//followupCall is one captured interaction followup webhook call: the
//payload_json form field plus the uploaded file, if any.
type followupCall struct {
	payloadJSON string
	fileName    string
	fileBody    []byte
}

//fakeREST is a stand-in for the Discord REST API. It records the calls the
//bot actually makes (asserted by the tests) and flags every other request,
//so an accidental real endpoint call or regression is visible.
type fakeREST struct {
	srv *httptest.Server

	mu         sync.Mutex
	callbacks  []string
	followups  []followupCall
	memberGETs []string
	unexpected []string
	memberBody string
}

//membersRe captures the user id of a GET /guilds/<g>/members/<u> call.
var membersRe = regexp.MustCompile(`/guilds/[^/]+/members/([^/]+)$`)

func newFakeREST(t *testing.T) *fakeREST {
	t.Helper()
	fr := &fakeREST{}
	fr.srv = httptest.NewServer(http.HandlerFunc(fr.handle))
	t.Cleanup(fr.srv.Close)
	return fr
}

//minimalMessageJSON is the canned answer for calls that decode a message;
//only the fields arikawa must not choke on are present.
const minimalMessageJSON = `{"id":"1","channel_id":"1","guild_id":"1","type":0,"content":"","timestamp":"2020-01-01T00:00:00.000Z","author":{"id":"1","username":"fake","discriminator":"0001"},"attachments":[],"embeds":[],"mentions":[],"mention_roles":[],"pinned":false,"tts":false}`

func (fr *fakeREST) handle(w http.ResponseWriter, req *http.Request) {
	p := req.URL.Path
	switch {
	case strings.HasSuffix(p, "/callback"):
		body, _ := ioutil.ReadAll(req.Body)
		fr.mu.Lock()
		fr.callbacks = append(fr.callbacks, string(body))
		fr.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)

	case strings.Contains(p, "/webhooks/"):
		if err := req.ParseMultipartForm(1 << 20); err != nil {
			fr.flag(req, "unparseable followup form: "+err.Error())
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		call := followupCall{payloadJSON: req.FormValue("payload_json")}
		if file, header, err := req.FormFile("file0"); err == nil {
			defer file.Close()
			call.fileName = header.Filename
			call.fileBody, _ = ioutil.ReadAll(file)
		}
		fr.mu.Lock()
		fr.followups = append(fr.followups, call)
		fr.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, minimalMessageJSON)

	case req.Method == "GET" && membersRe.MatchString(p):
		id := membersRe.FindStringSubmatch(p)[1]
		fr.mu.Lock()
		fr.memberGETs = append(fr.memberGETs, id)
		body := fr.memberBody
		fr.mu.Unlock()
		if body == "" {
			body = `{"user":{"id":"` + id + `","username":"nobody","discriminator":"0000"},"roles":[],"joined_at":"2020-01-01T00:00:00.000Z"}`
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)

	default:
		fr.flag(req, "unexpected endpoint")
		w.WriteHeader(http.StatusBadRequest)
	}
}

func (fr *fakeREST) flag(req *http.Request, why string) {
	fr.mu.Lock()
	fr.unexpected = append(fr.unexpected, req.Method+" "+req.URL.Path+" ("+why+")")
	fr.mu.Unlock()
}

func (fr *fakeREST) setMember(body string) {
	fr.mu.Lock()
	fr.memberBody = body
	fr.mu.Unlock()
}

func (fr *fakeREST) waitForCallback(t *testing.T) string {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		fr.mu.Lock()
		got := len(fr.callbacks) > 0
		var cb string
		if got {
			cb = fr.callbacks[0]
		}
		fr.mu.Unlock()
		if got {
			return cb
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no interaction callback reached the fake REST API")
	return ""
}

func (fr *fakeREST) waitForFollowup(t *testing.T) followupCall {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second) //covers the imageGen subprocess
	for time.Now().Before(deadline) {
		fr.mu.Lock()
		got := len(fr.followups) > 0
		var call followupCall
		if got {
			call = fr.followups[0]
		}
		fr.mu.Unlock()
		if got {
			return call
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no interaction followup reached the fake REST API")
	return followupCall{}
}

func (fr *fakeREST) memberIDs() []string {
	fr.mu.Lock()
	defer fr.mu.Unlock()
	out := make([]string, len(fr.memberGETs))
	copy(out, fr.memberGETs)
	return out
}

func (fr *fakeREST) Unexpected() []string {
	fr.mu.Lock()
	defer fr.mu.Unlock()
	out := make([]string, len(fr.unexpected))
	copy(out, fr.unexpected)
	return out
}

//apiRedirector is the seam that keeps arikawa's API client off discord.com:
//api.NewClient hardcodes https://discord.com/api/v9/... endpoint constants,
//but every request goes through this http driver, so the host can be
//rewritten to the fake REST server while the client's real transport does
//the rest.
type apiRedirector struct {
	base string
	real httpdriver.Client
}

func (d apiRedirector) NewRequest(ctx context.Context, method, rawURL string) (httpdriver.Request, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	target := d.base + u.Path
	if u.RawQuery != "" {
		target += "?" + u.RawQuery
	}
	return d.real.NewRequest(ctx, method, target)
}

func (d apiRedirector) Do(req httpdriver.Request) (httpdriver.Response, error) {
	return d.real.Do(req)
}

//fakeDiscord bundles the gateway and REST fakes for a test.
type fakeDiscord struct {
	gw   *fakeGateway
	rest *fakeREST
}

//startFakeDiscord builds a real arikawa state.State wired to both fakes and
//assigns it to the bot global. The gateway is preconstructed against the
//local socket (session.NewWithGateway) so Open never asks Discord for a
//gateway URL; the REST client is redirected to the fake server. The
//production event handlers are registered exactly as main() does.
func startFakeDiscord(t *testing.T) *fakeDiscord {
	t.Helper()

	rest := newFakeREST(t)
	gws := newFakeGateway(t)

	id := gateway.DefaultIdentifier(fakeBotToken)
	gt := gateway.NewCustomWithIdentifier("ws://"+gws.listener.Addr().String()+"/", id, nil)

	sess := session.NewWithGateway(gt, handler.New())
	sess.Client.Client.Client = apiRedirector{base: rest.srv.URL, real: httpdriver.NewClient()}

	bot = state.NewFromSession(sess, defaultstore.New())
	//The production handlers, exactly as main() registers them.
	bot.AddHandler(presenceUpdate)
	bot.AddHandler(newInteraction)
	bot.AddIntents(gateway.IntentGuildPresences)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := bot.Open(ctx); err != nil {
		t.Fatal("could not open the fake Discord session: " + err.Error())
	}

	t.Cleanup(func() {
		bot.Close()
		bot = nil
	})
	return &fakeDiscord{gw: gws, rest: rest}
}
