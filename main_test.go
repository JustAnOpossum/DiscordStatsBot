package main

import (
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/diamondburned/arikawa/v3/discord"
	"github.com/diamondburned/arikawa/v3/gateway"
	"go.mongodb.org/mongo-driver/bson"
)

// --- botRegistry ---

func TestRegistryAddGuildCountsOnce(t *testing.T) {
	r := newBotRegistry()
	if !r.addGuild("1") {
		t.Error("first add should report a new guild")
	}
	r.addGuild("2")
	if r.addGuild("1") {
		t.Error("re-adding a known guild should report not-new")
	}
	if got := r.guildCount(); got != 2 {
		t.Errorf("guild count = %d, want 2 (reconnect must not double-count)", got)
	}
}

func TestRegistryRemoveOnlyCountsKnown(t *testing.T) {
	r := newBotRegistry()
	r.addGuild("1")
	if !r.removeGuild("1") {
		t.Error("removing a known guild should report known")
	}
	if got := r.guildCount(); got != 0 {
		t.Errorf("guild count = %d, want 0", got)
	}
	//The drift fix: previously every GuildDelete decremented, so duplicate
	//or unknown removals after a restart pushed the count toward negative.
	if r.removeGuild("never-seen") {
		t.Error("removing an unknown guild should report not-known")
	}
	if got := r.guildCount(); got != 0 {
		t.Errorf("unknown removal changed the count to %d", got)
	}
}

func TestRegistryBots(t *testing.T) {
	r := newBotRegistry()
	if r.isBot("9") {
		t.Error("unknown id should not be a known bot")
	}
	r.noteBot("9")
	if !r.isBot("9") {
		t.Error("noted bot not recognised")
	}
}

func TestRegistryConcurrent(t *testing.T) {
	r := newBotRegistry()
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r.addGuild("g" + strconv.Itoa(i%8))
			r.noteBot("b" + strconv.Itoa(i))
			r.isBot("b" + strconv.Itoa(i))
			r.guildCount()
		}(i)
	}
	wg.Wait()
	if got := r.guildCount(); got != 8 {
		t.Errorf("guild count = %d, want 8", got)
	}
}

// --- guild handlers ---

func TestGuildAddedAndRemoved(t *testing.T) {
	registry = newBotRegistry()
	ev := &gateway.GuildCreateEvent{
		Guild: discord.Guild{ID: discord.GuildID(10), Name: "guild ten"},
		Members: []discord.Member{
			{User: discord.User{ID: discord.UserID(5), Bot: true}},
			{User: discord.User{ID: discord.UserID(6)}},
		},
	}
	guildAdded(ev)
	if registry.guildCount() != 1 {
		t.Errorf("guild count = %d, want 1", registry.guildCount())
	}
	if !registry.isBot("5") {
		t.Error("bot member not noted")
	}
	if registry.isBot("6") {
		t.Error("human member noted as bot")
	}
	//An API reconnect redelivers the same guild; it must not double-count.
	guildAdded(ev)
	if registry.guildCount() != 1 {
		t.Errorf("duplicate GuildCreate changed the count to %d", registry.guildCount())
	}

	guildRemoved(&gateway.GuildDeleteEvent{ID: 10})
	if registry.guildCount() != 0 {
		t.Errorf("guild count after removal = %d, want 0", registry.guildCount())
	}
	guildRemoved(&gateway.GuildDeleteEvent{ID: 99})
	if registry.guildCount() != 0 {
		t.Errorf("removal of an unknown guild changed the count to %d", registry.guildCount())
	}
}

// --- presenceUpdate ---

func presenceFrom(userID discord.UserID, isBot bool, guildID discord.GuildID, games ...string) *gateway.PresenceUpdateEvent {
	var acts []discord.Activity
	for _, g := range games {
		acts = append(acts, discord.Activity{Name: g})
	}
	return &gateway.PresenceUpdateEvent{
		Presence: discord.Presence{
			GuildID:    guildID,
			User:       discord.User{ID: userID, Bot: isBot},
			Activities: acts,
		},
	}
}

//useBlacklist swaps the guild blacklist global for the test's lifetime.
func useBlacklist(ids ...string) {
	guildBlacklist = ids
}

func TestPresenceUpdateFiltering(t *testing.T) {
	useMongoCollections(t)
	resetUsers()
	useBlacklist("666")
	ctx := testCtx(t)

	//Bot authors are noted but never tracked.
	presenceUpdate(presenceFrom(9, true, 1, "Some Game"))
	if users.exists("9") {
		t.Error("bot user was tracked")
	}
	if !registry.isBot("9") {
		t.Error("bot presence did not note the bot")
	}

	//A user known to be a bot (from guild members) is skipped even when the
	//presence itself does not flag it.
	registry.noteBot("55")
	presenceUpdate(presenceFrom(55, false, 1, "Craftopia"))
	if users.exists("55") {
		t.Error("known bot was tracked")
	}

	//Blacklisted guilds are skipped entirely.
	presenceUpdate(presenceFrom(11, false, 666, "Bot List Game"))
	if users.exists("11") {
		t.Error("presence from a blacklisted guild was tracked")
	}

	//Users who opted out are skipped.
	if _, err := settingCollection.InsertOne(ctx, setting{ID: "21", GraphType: "bar", MentionForStats: true, Disable: true}); err != nil {
		t.Fatal(err)
	}
	presenceUpdate(presenceFrom(21, false, 1, "Elden Ring"))
	if users.exists("21") {
		t.Error("disabled user was tracked")
	}
}

func TestPresenceUpdateTracksAndStopsGames(t *testing.T) {
	useMongoCollections(t)
	resetUsers()
	useBlacklist()
	ctx := testCtx(t)
	if _, err := settingCollection.InsertOne(ctx, setting{ID: "42", GraphType: "bar", MentionForStats: true}); err != nil {
		t.Fatal(err)
	}

	presenceUpdate(presenceFrom(42, false, 1, "Half-Life 3", "Custom Status"))
	u := users.get("42")
	if u == nil {
		t.Fatal("user not tracked")
	}
	if !u.gameExists("Half-Life 3") {
		t.Error("activity not tracked as playing")
	}
	if u.gameExists("Custom Status") {
		t.Error("Custom Status must never be tracked as a game")
	}

	//The activity vanishing stops the game and persists the session.
	presenceUpdate(presenceFrom(42, false, 1))
	if u.gameExists("Half-Life 3") {
		t.Error("game missing from presence should be stopped")
	}
	var saved stat
	if err := statsCollection.FindOne(ctx, bson.M{"id": "42", "game": "Half-Life 3"}).Decode(&saved); err != nil {
		t.Error("stopping a game should persist a stat document: " + err.Error())
	}
}

func TestPresenceUpdateSeedsSettingsForNewUsers(t *testing.T) {
	useMongoCollections(t)
	resetUsers()
	useBlacklist()

	presenceUpdate(presenceFrom(43, false, 1, "New User Game"))
	if !users.exists("43") {
		t.Fatal("user not tracked")
	}
	n, err := settingCollection.CountDocuments(testCtx(t), bson.M{"id": "43"})
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("new user should get default settings, found %d documents", n)
	}
}

// --- DM routing ---

func TestReplyToDMOpensMenuWhenNoneActive(t *testing.T) {
	resetMenus()
	text, embeds := replyToDM(messageFrom(7, "hello"))
	if text != "" {
		t.Errorf("menu opening should answer with embeds only, got text %q", text)
	}
	if len(embeds) == 0 {
		t.Error("menu opening returned no embeds")
	}
	if _, ok := menus["7"]; !ok {
		t.Error("menu opening did not register the menu")
	}
}

func TestReplyToDMRoutesMenuSteps(t *testing.T) {
	//No setting chosen yet: the message goes to handleMsgInit.
	resetMenus()
	menus["7"] = newTestMenu("7", "", nil)
	text, embeds := replyToDM(messageFrom(7, "graph"))
	if len(embeds) != 0 {
		t.Error("menu steps answer with text, not embeds")
	}
	if !strings.Contains(text, "graph Settings") {
		t.Errorf("choice did not reach handleMsgInit: %q", text)
	}

	//Setting chosen: the message goes to handleMsgSetting.
	resetMenus()
	menus["7"] = newTestMenu("7", "graph", []string{"bar", "pie"})
	text, _ = replyToDM(messageFrom(7, "cancel"))
	if text != "Cancelled" {
		t.Errorf("active setting change did not reach handleMsgSetting: %q", text)
	}
}

func TestMentionsBotOnlyFirstMentionOfSelf(t *testing.T) {
	me := discord.UserID(1)
	if mentionsBot(me, nil) {
		t.Error("no mentions should not reply")
	}
	if mentionsBot(me, []discord.GuildUser{{User: discord.User{ID: discord.UserID(2)}}, {User: discord.User{ID: me}}}) {
		t.Error("mentioning someone else first should not reply")
	}
	if !mentionsBot(me, []discord.GuildUser{{User: discord.User{ID: me}}}) {
		t.Error("the bot as first mention should reply")
	}
}

// --- interaction target ---

func TestInteractionTargetUserID(t *testing.T) {
	//Built by JSON decoding so the test does not depend on the option
	//struct's field layout; type 6 is the user option.
	var data discord.CommandInteraction
	if err := json.Unmarshal([]byte(`{"options":[{"name":"user","type":6,"value":"123456789"}]}`), &data); err != nil {
		t.Fatal(err)
	}
	uid, ok := interactionTargetUserID(&gateway.InteractionCreateEvent{
		InteractionEvent: discord.InteractionEvent{Data: &data},
	})
	if !ok || uid != discord.UserID(123456789) {
		t.Errorf("target = %d/%v, want 123456789/true", uid, ok)
	}

	//No options means the invoker's own stats, not a resolved target.
	if _, ok := interactionTargetUserID(&gateway.InteractionCreateEvent{
		InteractionEvent: discord.InteractionEvent{Data: &discord.CommandInteraction{}},
	}); ok {
		t.Error("option-less command should report no target")
	}

	//A non-command payload must not panic the handler.
	if _, ok := interactionTargetUserID(&gateway.InteractionCreateEvent{}); ok {
		t.Error("absent command data should report no target")
	}
}

// --- caption ---

func TestBuildCaption(t *testing.T) {
	cases := []struct {
		top5 string
		want string
	}{
		{"A\nB\nC\n", "Here your stats! \n(A, B, C)"},
		{"A\nB\nC\nD\nE\n", "Here your stats! \n(A, B, C, D, E)"},
		{"Solo\n", "Here your stats! \n(Solo)"},
		//With zero games the original loop never appended, leaving the
		//paren unopened-behind; behaviour pinned, not blessed.
		{"", "Here your stats! \n("},
	}
	for _, c := range cases {
		if got := buildCaption(c.top5); got != c.want {
			t.Errorf("buildCaption(%q) = %q, want %q", c.top5, got, c.want)
		}
	}
}

// --- config ---

func TestParseAppID(t *testing.T) {
	id, err := parseAppID("123456789012345678")
	if err != nil || uint64(id) != 123456789012345678 {
		t.Errorf("valid id parsed as %d/%v", id, err)
	}
	for _, bad := range []string{"", "abc", "-5", "1.5", "99999999999999999999"} {
		if _, err := parseAppID(bad); err == nil {
			t.Errorf("parseAppID(%q) should have failed", bad)
		}
	}
}
