//User struct and methods.
//User is the core component since everyone with the bot is a "user"

package main

import (
	"context"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

//Global to hold the container so it can be accessed by any method
var users = container{users: make(map[string]*user)}

type game struct {
	name        string
	timeStarted time.Time
}

type user struct {
	userID       string
	currentGames map[string]game
	mutex        sync.Mutex
}

//Method called when a user starts playing a game
func (u *user) startPlaying(name string) {
	u.mutex.Lock()
	defer u.mutex.Unlock()
	//The map is checked directly: gameExists takes the same mutex.
	if _, ok := u.currentGames[name]; ok {
		return
	}
	u.currentGames[name] = game{name: name, timeStarted: time.Now()}
}

//Method called when a user stops playing the game
func (u *user) stopPlaying(name string) {
	u.mutex.Lock()
	defer u.mutex.Unlock()
	g, ok := u.currentGames[name]
	if !ok {
		return
	}
	time := time.Since(g.timeStarted)
	u.saveTime(time.Hours(), g.name)
	delete(u.currentGames, name)
}

//Saves the time to the database
func (u *user) saveTime(timePlaying float64, game string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var userStat stat
	err := statsCollection.FindOne(ctx, bson.M{"id": u.userID, "game": game}).Decode(&userStat)
	//Called if there are no games with this name and it inserts the first game
	if err == mongo.ErrNoDocuments {
		statsCollection.InsertOne(ctx, stat{ID: u.userID, Game: game, Hours: timePlaying, Ignore: false})
		return
	}
	statsCollection.UpdateOne(ctx, bson.M{"id": u.userID, "game": game}, bson.M{"$set": bson.M{"hours": userStat.Hours + timePlaying}})
}

//Checks to see if a game exists in their currently playing games
func (u *user) gameExists(name string) bool {
	//The map read must hold the mutex: presence handlers run concurrently
	//and can start/stop games for the same user while this reads.
	u.mutex.Lock()
	defer u.mutex.Unlock()
	_, ok := u.currentGames[name]
	return ok
}

//Creates the settings or the user
func (u *user) createSettings() {
	ctx, close := context.WithTimeout(context.Background(), time.Second*5)
	defer close()
	settingCollection.InsertOne(ctx, setting{ID: u.userID, GraphType: "bar", MentionForStats: true, Disable: false})
}

//playingGames returns a copy of the names currently tracked as playing, so
//callers can act on the list without ranging currentGames unguarded.
func (u *user) playingGames() []string {
	u.mutex.Lock()
	defer u.mutex.Unlock()
	names := make([]string, 0, len(u.currentGames))
	for name := range u.currentGames {
		names = append(names, name)
	}
	return names
}

//Struct to hold the users and methods to add and get
type container struct {
	mutex sync.Mutex
	users map[string]*user
}

//Creates a new user and adds it to the container
func (c *container) add(userID string) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	//The map is checked directly: exists takes the same mutex.
	if _, ok := c.users[userID]; ok {
		return
	}
	c.users[userID] = &user{userID: userID, currentGames: make(map[string]game)}
}

//Checks to see if the user exists
func (c *container) exists(userID string) bool {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	_, ok := c.users[userID]
	return ok
}

func (c *container) get(userID string) *user {
	//Map access is guarded like add/exists; the returned pointer's own
	//methods carry their own mutex.
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.users[userID]
}

//Removes a user from the container (settings disable/delete flow).
func (c *container) remove(userID string) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	delete(c.users, userID)
}
