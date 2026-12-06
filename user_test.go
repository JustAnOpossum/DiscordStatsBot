package main

import (
	"strconv"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"
)

//resetUsers gives a test a fresh container so the shared global never leaks
//state between tests.
func resetUsers() {
	users = container{users: make(map[string]*user)}
}

func TestStartPlaying(t *testing.T) {
	resetUsers()
	users.add("123")
	users.get("123").startPlaying("game1")
	if _, ok := users.get("123").currentGames["game1"]; !ok {
		t.Error("game1 was not tracked")
	}
}

func TestStartPlayingDoesNotResetStartedTime(t *testing.T) {
	resetUsers()
	users.add("123")
	started := time.Now().Add(-time.Hour)
	users.get("123").currentGames["game1"] = game{name: "game1", timeStarted: started}
	//A redundant presence update for an already tracked game must not
	//restart the clock and lose the time already played.
	users.get("123").startPlaying("game1")
	if got := users.get("123").currentGames["game1"].timeStarted; !got.Equal(started) {
		t.Error("re-tracking a running game reset its start time")
	}
}

func TestGameExists(t *testing.T) {
	resetUsers()
	users.add("123")
	u := users.get("123")
	if u.gameExists("game1") {
		t.Error("gameExists was true for an untracked game")
	}
	u.currentGames["game1"] = game{name: "game1", timeStarted: time.Now()}
	if !u.gameExists("game1") {
		t.Error("gameExists was false for a tracked game")
	}
}

func TestStopPlaying(t *testing.T) {
	useMongoCollections(t)
	resetUsers()
	ctx := testCtx(t)

	users.add("123")
	u := users.get("123")
	//The started time is seeded rather than slept for so the test asserts
	//the saved hours exactly and stays fast.
	u.currentGames["game1"] = game{name: "game1", timeStarted: time.Now().Add(-2 * time.Hour)}
	u.stopPlaying("game1")

	var first stat
	if err := statsCollection.FindOne(ctx, bson.M{"id": "123", "game": "game1"}).Decode(&first); err != nil {
		t.Fatal("Error looking up item " + err.Error())
	}
	if first.Hours < 1.9 || first.Hours > 2.1 {
		t.Errorf("first save stored %v hours, want ~2", first.Hours)
	}

	u.currentGames["game1"] = game{name: "game1", timeStarted: time.Now().Add(-3 * time.Hour)}
	u.stopPlaying("game1")

	var second stat
	if err := statsCollection.FindOne(ctx, bson.M{"id": "123", "game": "game1"}).Decode(&second); err != nil {
		t.Fatal("Error looking up item " + err.Error())
	}
	if second.Hours < 4.9 || second.Hours > 5.1 {
		t.Errorf("second save stored %v hours, want ~5 (accumulated)", second.Hours)
	}
	if u.gameExists("game1") {
		t.Error("stopped game is still tracked as playing")
	}
}

func TestStopPlayingUnknownGameWritesNothing(t *testing.T) {
	useMongoCollections(t)
	resetUsers()
	users.add("123")
	users.get("123").stopPlaying("never played")

	n, err := statsCollection.CountDocuments(testCtx(t), bson.M{})
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("stopping an untracked game wrote %d stat documents", n)
	}
}

func TestCreateSettingsDefaults(t *testing.T) {
	useMongoCollections(t)
	resetUsers()
	users.add("123")
	users.get("123").createSettings()

	var s setting
	if err := settingCollection.FindOne(testCtx(t), bson.M{"id": "123"}).Decode(&s); err != nil {
		t.Fatal(err)
	}
	if s.ID != "123" || s.GraphType != "bar" || !s.MentionForStats || s.Disable {
		t.Errorf("unexpected default settings: %+v", s)
	}
}

func TestContainerAddKeepsExistingUser(t *testing.T) {
	resetUsers()
	users.add("123")
	users.get("123").currentGames["game1"] = game{name: "game1", timeStarted: time.Now()}
	//guildAdded/presenceUpdate can re-add a known user; that must not wipe
	//the games being tracked.
	users.add("123")
	if !users.get("123").gameExists("game1") {
		t.Error("re-adding an existing user wiped their tracked games")
	}
}

func TestContainerGetMissingUserReturnsNil(t *testing.T) {
	resetUsers()
	if users.exists("nobody") {
		t.Error("exists was true for an unknown user")
	}
	if u := users.get("nobody"); u != nil {
		t.Errorf("get of an unknown user should be nil, got %+v", u)
	}
}

//TestConcurrentTracking drives the container and a user from many goroutines
//to exercise their mutexes; run with -race to catch unsynchronised access.
func TestConcurrentTracking(t *testing.T) {
	resetUsers()
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := strconv.Itoa(i % 4)
			users.add(id)
			u := users.get(id)
			if u == nil {
				t.Errorf("user %s missing right after add", id)
				return
			}
			name := "game" + strconv.Itoa(i)
			u.startPlaying(name)
			if !u.gameExists(name) {
				t.Errorf("game %s not tracked after startPlaying", name)
			}
		}(i)
	}
	wg.Wait()
	for _, id := range []string{"0", "1", "2", "3"} {
		if n := len(users.get(id).currentGames); n != 8 {
			t.Errorf("user %s tracks %d games, want 8", id, n)
		}
	}
}
