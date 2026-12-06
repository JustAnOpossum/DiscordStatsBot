//registry.go
//Accounting for the guilds the bot is in and the users known to be bots.
//Replaces the bare globals (totalGuilds, guilds, bots) the handlers used to
//mutate without synchronisation.

package main

import "sync"

type botRegistry struct {
	mutex       sync.Mutex
	guilds      map[string]bool
	bots        map[string]bool
	totalGuilds int
}

func newBotRegistry() *botRegistry {
	return &botRegistry{
		guilds: make(map[string]bool),
		bots:   make(map[string]bool),
	}
}

//addGuild records a guild and reports whether it was newly seen; the total
//only grows once per guild, so API reconnects cannot double-count.
func (r *botRegistry) addGuild(id string) bool {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	if r.guilds[id] {
		return false
	}
	r.guilds[id] = true
	r.totalGuilds++
	return true
}

//removeGuild forgets a guild and reports whether it was known; the total
//only drops for known guilds, so removals without a matching add (restart
//mid-handshake) cannot drift the count downward.
func (r *botRegistry) removeGuild(id string) bool {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	if !r.guilds[id] {
		return false
	}
	delete(r.guilds, id)
	r.totalGuilds--
	return true
}

func (r *botRegistry) guildCount() int {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	return r.totalGuilds
}

func (r *botRegistry) noteBot(id string) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.bots[id] = true
}

func (r *botRegistry) isBot(id string) bool {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	return r.bots[id]
}
