package main

import (
	"strings"
	"testing"
	"time"

	"github.com/diamondburned/arikawa/v3/discord"
	"github.com/diamondburned/arikawa/v3/gateway"
	"go.mongodb.org/mongo-driver/bson"
)

//resetMenus gives a test a clean settings-menu registry.
func resetMenus() {
	menus = make(map[string]*settingsMenu)
}

//newTestMenu builds a menu mid-flow with a long timer so stopMenu's
//timer.Stop() is always safe.
func newTestMenu(userID, settingChange string, options []string) *settingsMenu {
	return &settingsMenu{
		inMenu:        true,
		userID:        userID,
		settingChange: settingChange,
		options:       options,
		timer:         time.NewTimer(time.Hour),
	}
}

func messageFrom(userID discord.UserID, content string) *gateway.MessageCreateEvent {
	return &gateway.MessageCreateEvent{
		Message: discord.Message{
			Author:  discord.User{ID: userID},
			Content: content,
		},
	}
}

func TestStartMenuRegistersAndStopRemoves(t *testing.T) {
	resetMenus()
	started := startMenu(messageFrom(7, ""))
	if len(started) == 0 {
		t.Error("startMenu returned no embed to show the user")
	}
	s, ok := menus["7"]
	if !ok {
		t.Fatal("startMenu did not register the menu for the user")
	}
	stopMenu(s)
	if _, ok := menus["7"]; ok {
		t.Error("stopMenu left the menu registered")
	}
}

func TestHandleMsgInitAcceptsEveryValidSetting(t *testing.T) {
	//graph, mention, disable and delete need no database to open; hide and
	//show are covered by TestGenSettingHideShowListGames.
	resetMenus()
	for _, name := range []string{"graph", "mention", "disable", "delete"} {
		s := newTestMenu("7", "", nil)
		reply := s.handleMsgInit(messageFrom(7, name))
		if strings.Contains(reply, "Error") {
			t.Errorf("%q rejected: %s", name, reply)
		}
		if s.settingChange != name {
			t.Errorf("settingChange = %q, want %q", s.settingChange, name)
		}
	}
}

func TestHandleMsgInitIsCaseInsensitive(t *testing.T) {
	resetMenus()
	s := newTestMenu("7", "", nil)
	s.handleMsgInit(messageFrom(7, "GRAPH"))
	if s.settingChange != "graph" {
		t.Errorf("settingChange = %q, want lowercased graph", s.settingChange)
	}
}

func TestHandleMsgInitRejectsInvalidSetting(t *testing.T) {
	resetMenus()
	s := newTestMenu("7", "", nil)
	reply := s.handleMsgInit(messageFrom(7, "not-a-setting"))
	if !strings.Contains(reply, "Error: Invalid setting") {
		t.Errorf("invalid setting accepted: %s", reply)
	}
	if s.settingChange != "" {
		t.Error("an invalid choice started a setting change")
	}
}

func TestGenSettingOptionLists(t *testing.T) {
	//The option slices drive handleMsgSetting's number-to-value lookup, so
	//their exact contents and order are the contract.
	graphStr, graph := genSetting("graph", "7")
	if len(graph) != 2 || graph[0] != "bar" || graph[1] != "pie" {
		t.Errorf("graph options = %v", graph)
	}
	if !strings.Contains(graphStr, "1. Bar") {
		t.Errorf("graph prompt = %q", graphStr)
	}

	mentionStr, mention := genSetting("mention", "7")
	if len(mention) != 2 || mention[0] != "true" || mention[1] != "false" {
		t.Errorf("mention options = %v", mention)
	}
	if !strings.Contains(mentionStr, "1. Mentions Enabled") {
		t.Errorf("mention prompt = %q", mentionStr)
	}

	//disable lists the new value, so enabling comes first.
	disableStr, disable := genSetting("disable", "7")
	if len(disable) != 2 || disable[0] != "false" || disable[1] != "true" {
		t.Errorf("disable options = %v", disable)
	}
	if !strings.Contains(disableStr, "1. Enable data collection") {
		t.Errorf("disable prompt = %q", disableStr)
	}

	_, del := genSetting("delete", "7")
	if len(del) != 1 || del[0] != "delete" {
		t.Errorf("delete options = %v", del)
	}

	//Unknown settings must not panic or return options.
	_, unknown := genSetting("frobnicate", "7")
	if len(unknown) != 0 {
		t.Errorf("unknown setting returned options %v", unknown)
	}
}

func TestGenSettingHideShowListGames(t *testing.T) {
	useMongoCollections(t)
	ctx := testCtx(t)
	seed := []stat{
		{ID: "7", Game: "Visible", Hours: 1},
		{ID: "7", Game: "Hidden", Hours: 2, Ignore: true},
	}
	for _, s := range seed {
		if _, err := statsCollection.InsertOne(ctx, s); err != nil {
			t.Fatal(err)
		}
	}

	//hide offers the games that are currently visible, show the hidden ones.
	_, hideOpts := genSetting("hide", "7")
	if len(hideOpts) != 1 || hideOpts[0] != "Visible" {
		t.Errorf("hide options = %v, want [Visible]", hideOpts)
	}
	_, showOpts := genSetting("show", "7")
	if len(showOpts) != 1 || showOpts[0] != "Hidden" {
		t.Errorf("show options = %v, want [Hidden]", showOpts)
	}

	//A user with no games gets no options, so no numeric choice can save.
	_, noneOpts := genSetting("hide", "99")
	if len(noneOpts) != 0 {
		t.Errorf("empty account should offer nothing, got %v", noneOpts)
	}
}

func TestHandleMsgInitHidePopulatesMenuOptions(t *testing.T) {
	useMongoCollections(t)
	ctx := testCtx(t)
	if _, err := statsCollection.InsertOne(ctx, stat{ID: "7", Game: "Visible", Hours: 1}); err != nil {
		t.Fatal(err)
	}
	s := newTestMenu("7", "", nil)
	s.handleMsgInit(messageFrom(7, "hide"))
	if s.settingChange != "hide" {
		t.Fatalf("settingChange = %q", s.settingChange)
	}
	if len(s.options) != 1 || s.options[0] != "Visible" {
		t.Errorf("menu options after choosing hide = %v", s.options)
	}
}

func TestHandleMsgSettingCancelClosesMenu(t *testing.T) {
	resetMenus()
	s := newTestMenu("7", "graph", []string{"bar", "pie"})
	menus["7"] = s
	if got := s.handleMsgSetting(messageFrom(7, "cancel")); got != "Cancelled" {
		t.Errorf("reply = %q, want Cancelled", got)
	}
	if _, ok := menus["7"]; ok {
		t.Error("cancel left the menu open")
	}
}

func TestHandleMsgSettingRejectsNonNumericOption(t *testing.T) {
	resetMenus()
	s := newTestMenu("7", "graph", []string{"bar", "pie"})
	menus["7"] = s
	got := s.handleMsgSetting(messageFrom(7, "pie"))
	if !strings.Contains(got, "Error: Invalid option") {
		t.Errorf("non-numeric choice accepted: %s", got)
	}
	if _, ok := menus["7"]; !ok {
		t.Error("an invalid choice must not close the menu")
	}
}

//TestHandleMsgSettingRejectsZeroAndNegative documents the bound fixed after
//these tests: previously "0" passed the only (upper) bound check and save()
//indexed the options slice out of range, panicking the bot.
func TestHandleMsgSettingRejectsZeroAndNegative(t *testing.T) {
	for _, choice := range []string{"0", "-1"} {
		resetMenus()
		s := newTestMenu("7", "graph", []string{"bar", "pie"})
		menus["7"] = s
		got := s.handleMsgSetting(messageFrom(7, choice))
		if !strings.Contains(got, "Error: Invalid option") {
			t.Errorf("choice %q accepted: %s", choice, got)
		}
		if _, ok := menus["7"]; !ok {
			t.Errorf("choice %q must not close the menu", choice)
		}
	}
}

func TestHandleMsgSettingRejectsOutOfRange(t *testing.T) {
	resetMenus()
	s := newTestMenu("7", "graph", []string{"bar", "pie"})
	menus["7"] = s
	got := s.handleMsgSetting(messageFrom(7, "9"))
	if !strings.Contains(got, "Error: Invalid option") {
		t.Errorf("out-of-range choice accepted: %s", got)
	}
}

func TestHandleMsgSettingSavesAndClosesMenu(t *testing.T) {
	useMongoCollections(t)
	resetMenus()
	ctx := testCtx(t)
	if _, err := settingCollection.InsertOne(ctx, setting{ID: "7", GraphType: "bar", MentionForStats: true}); err != nil {
		t.Fatal(err)
	}

	s := newTestMenu("7", "graph", []string{"bar", "pie"})
	menus["7"] = s
	got := s.handleMsgSetting(messageFrom(7, "2"))
	if got != "Setting Saved!" {
		t.Errorf("reply = %q", got)
	}
	if _, ok := menus["7"]; ok {
		t.Error("a successful save left the menu open")
	}
	var saved setting
	if err := settingCollection.FindOne(ctx, bson.M{"id": "7"}).Decode(&saved); err != nil {
		t.Fatal(err)
	}
	if saved.GraphType != "pie" {
		t.Errorf("graph type = %q, want pie", saved.GraphType)
	}
}

//seedSettings stores the default settings row for the save tests.
func seedSettings(t *testing.T, id string) {
	t.Helper()
	_, err := settingCollection.InsertOne(testCtx(t), setting{ID: id, GraphType: "bar", MentionForStats: true, Disable: false})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSaveGraph(t *testing.T) {
	useMongoCollections(t)
	seedSettings(t, "7")
	s := newTestMenu("7", "graph", []string{"bar", "pie"})
	s.save(1)
	var saved setting
	if err := settingCollection.FindOne(testCtx(t), bson.M{"id": "7"}).Decode(&saved); err != nil {
		t.Fatal(err)
	}
	if saved.GraphType != "pie" {
		t.Errorf("graph type = %q, want pie", saved.GraphType)
	}
}

func TestSaveHideAndShowToggleIgnore(t *testing.T) {
	useMongoCollections(t)
	ctx := testCtx(t)
	if _, err := statsCollection.InsertOne(ctx, stat{ID: "7", Game: "game1", Hours: 1}); err != nil {
		t.Fatal(err)
	}

	hidden := newTestMenu("7", "hide", []string{"game1"})
	hidden.save(0)
	var doc stat
	if err := statsCollection.FindOne(ctx, bson.M{"id": "7", "game": "game1"}).Decode(&doc); err != nil {
		t.Fatal(err)
	}
	if !doc.Ignore {
		t.Error("hide did not set ignore on the stat")
	}

	shown := newTestMenu("7", "show", []string{"game1"})
	shown.save(0)
	if err := statsCollection.FindOne(ctx, bson.M{"id": "7", "game": "game1"}).Decode(&doc); err != nil {
		t.Fatal(err)
	}
	if doc.Ignore {
		t.Error("show did not clear ignore on the stat")
	}
}

func TestSaveMention(t *testing.T) {
	useMongoCollections(t)
	seedSettings(t, "7")
	s := newTestMenu("7", "mention", []string{"true", "false"})
	s.save(1)
	var saved setting
	if err := settingCollection.FindOne(testCtx(t), bson.M{"id": "7"}).Decode(&saved); err != nil {
		t.Fatal(err)
	}
	if saved.MentionForStats {
		t.Error("choosing Mentions Disabled left MentionForStats true")
	}
}

func TestSaveDisableDisablesAndEvictsUser(t *testing.T) {
	useMongoCollections(t)
	resetUsers()
	seedSettings(t, "7")
	users.add("7")

	s := newTestMenu("7", "disable", []string{"false", "true"})
	s.save(1)

	var saved setting
	if err := settingCollection.FindOne(testCtx(t), bson.M{"id": "7"}).Decode(&saved); err != nil {
		t.Fatal(err)
	}
	if !saved.Disable {
		t.Error("disable choice left the setting false")
	}
	//The user must be evicted so their tracked time stops accumulating.
	if users.exists("7") {
		t.Error("disabling did not evict the user from the live container")
	}
}

func TestSaveDeleteClearsEverything(t *testing.T) {
	useMongoCollections(t)
	resetUsers()
	seedSettings(t, "7")
	ctx := testCtx(t)
	for _, g := range []string{"game1", "game2"} {
		if _, err := statsCollection.InsertOne(ctx, stat{ID: "7", Game: g, Hours: 1}); err != nil {
			t.Fatal(err)
		}
	}
	users.add("7")

	s := newTestMenu("7", "delete", []string{"delete"})
	s.save(0)

	if n, err := settingCollection.CountDocuments(ctx, bson.M{"id": "7"}); err != nil {
		t.Fatal(err)
	} else if n != 0 {
		t.Errorf("delete left %d settings documents", n)
	}
	if n, err := statsCollection.CountDocuments(ctx, bson.M{"id": "7"}); err != nil {
		t.Fatal(err)
	} else if n != 0 {
		t.Errorf("delete left %d stat documents", n)
	}
	if users.exists("7") {
		t.Error("delete did not evict the user from the live container")
	}
}
