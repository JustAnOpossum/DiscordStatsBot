//Main go file.

package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/diamondburned/arikawa/v3/api"
	"github.com/diamondburned/arikawa/v3/discord"
	"github.com/diamondburned/arikawa/v3/gateway"
	"github.com/diamondburned/arikawa/v3/state"
	"github.com/diamondburned/arikawa/v3/utils/json/option"
	"github.com/diamondburned/arikawa/v3/utils/sendpart"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.mongodb.org/mongo-driver/mongo/readpref"
)

var bot *state.State

var registry = newBotRegistry()

var guildBlacklist []string

var statsCollection *mongo.Collection
var iconCollection *mongo.Collection
var settingCollection *mongo.Collection

//The steps that main takes to start are
//1. Connects to discord and set's up bot.
//2. Adds the handlers for discord
func main() {
	//Loads environment variables from the .env file for the current APP_ENV.
	loadEnv()

	//Sets up the connection to the database
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(os.Getenv("DB_STRING")))
	if err != nil {
		panic(err)
	}
	defer client.Disconnect(ctx)
	//Pings the server to make sure it is online
	err = client.Ping(ctx, readpref.Primary())
	if err != nil {
		panic(err)
	}
	//Adds the collections to the global vars so the program can access them
	statsCollection = client.Database("statbot").Collection("gamestats")
	iconCollection = client.Database("statbot").Collection("gameicons")
	settingCollection = client.Database("statbot").Collection("settings")

	//Sets up a bool so that indexes can be created with no duplicates
	noRepeats := true
	//Sets the index for the stats collection
	statsCollection.Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.M{"id": 1, "game": 1}, Options: &options.IndexOptions{Unique: &noRepeats}})
	//Sets the index for the icon collection
	iconCollection.Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.M{"name": 1}, Options: &options.IndexOptions{Unique: &noRepeats}})
	//Sets the index for the settings collection
	settingCollection.Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.M{"id": 1}, Options: &options.IndexOptions{Unique: &noRepeats}})

	//Set's up the connection to discords api.
	session := state.New("Bot " + os.Getenv("BOT_TOKEN"))
	//Adds handalers for bot
	session.AddHandler(presenceUpdate)
	session.AddHandler(guildAdded)
	session.AddHandler(newMessage)
	session.AddHandler(newInteraction)
	session.AddHandler(guildRemoved)
	//Identifies intents to receive
	session.AddIntents(gateway.IntentGuilds | gateway.IntentGuildPresences | gateway.IntentGuildMessages | gateway.IntentDirectMessages | gateway.IntentGuildIntegrations)
	bot = session
	if err != nil {
		panic(err)
	}
	discordCtx, discordCancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer discordCancel()
	err = session.Open(discordCtx)
	if err != nil {
		panic(err)
	}
	defer session.Close()

	//Loads guild blacklist
	blacklists := os.Getenv("BLACKLIST")
	guildBlacklist = strings.Split(blacklists, ",")

	//Registers slash and user commands
	applicationID := appID()
	_, err = session.CreateCommand(applicationID, api.CreateCommandData{Name: "getstats", Description: "Create a graph of your hours in games.", Options: nil, NoDefaultPermission: false, Type: discord.ChatInputCommand})
	if err != nil {
		panic(err)
	}
	//Slash command for getting other users stats
	_, err = session.CreateCommand(applicationID, api.CreateCommandData{Name: "getuserstats", Description: "Get stats for another user.", Options: discord.CommandOptions{&discord.UserOption{OptionName: "user", Description: "User to get stats for", Required: true}}, NoDefaultPermission: false, Type: discord.ChatInputCommand})
	if err != nil {
		panic(err)
	}

	updateGuildsTicker := time.NewTicker(1 * time.Minute)

	//Updates the ammount of servers the bot is in
	go func() {
		for {
			<-updateGuildsTicker.C
			session.Gateway().Send(context.Background(), &gateway.UpdatePresenceCommand{Activities: []discord.Activity{{Name: "Tracking Stats For " + strconv.Itoa(registry.guildCount()) + " Servers!", Type: discord.GameActivity}}})
		}
	}()

	fmt.Println("Bot is started!")

	<-discordCtx.Done()
}

//Called when a new message comes in
//Handles methods for both the DM channel and the mentioning for stats
func newMessage(m *gateway.MessageCreateEvent) {
	if m.Author.Bot {
		return
	}

	if m.GuildID == 0 {
		text, embeds := replyToDM(m)
		if len(embeds) > 0 {
			bot.SendMessageComplex(m.ChannelID, api.SendMessageData{Embeds: embeds})
			return
		}
		bot.SendMessageComplex(m.ChannelID, api.SendMessageData{Content: text})
	} else {
		//Inital checks to make sure the bot is mentioned
		me, _ := bot.Me()
		if !mentionsBot(me.ID, m.Mentions) {
			return
		}
		bot.SendMessageComplex(m.ChannelID, api.SendMessageData{Content: mentionReply})

	}
}

//replyToDM decides the answer to a direct message: the opening menu when no
//settings menu is in progress for this user, otherwise the current step of
//the menu. Opening answers with embeds, steps answer with text.
func replyToDM(m *gateway.MessageCreateEvent) (string, []discord.Embed) {
	//Two cases, if settings in in progress than hand it to the settings menu and if it isn't send initial message and start menu
	if s, ok := menus[m.Author.ID.String()]; ok {
		if s.settingChange == "" {
			return s.handleMsgInit(m), nil
		}
		return s.handleMsgSetting(m), nil
	}
	return "", startMenu(m)
}

//mentionReply is the canned answer for still mentioning the bot in a guild.
const mentionReply = "Please use `/getstats` now! Thank you!"

//mentionsBot reports whether a guild message should be answered: only when
//the first mention is the bot itself.
func mentionsBot(meID discord.UserID, mentions []discord.GuildUser) bool {
	return len(mentions) > 0 && mentions[0].ID == meID
}

//Called when guild is created, used to track how many guilds the bot is in
func guildAdded(g *gateway.GuildCreateEvent) {
	//The registry dedups in case of API reconnect redelivering the guild.
	registry.addGuild(g.Guild.ID.String())

	//Tracks the state for bota to be checked aganst later
	for i := range g.Members {
		if g.Members[i].User.Bot {
			registry.noteBot(g.Members[i].User.ID.String())
		}
	}
}

func guildRemoved(g *gateway.GuildDeleteEvent) {
	//The registry only decrements for a guild it knows, so a removal
	//without a matching add cannot drift the count.
	registry.removeGuild(g.ID.String())
}

//Handles presence update
func presenceUpdate(p *gateway.PresenceUpdateEvent) {
	//Inital checks to weed out bad data
	activities := p.Activities
	userID := p.User.ID.String()
	//The first update for a bot is true so this tracks if a bot is added or becomes online
	if p.User.Bot {
		registry.noteBot(userID)
	}
	//Checks to see if a user is a known bot
	if registry.isBot(userID) {
		return
	}
	//Makes sure the guild it is from is not on the blacklist (For bot list servers)
	for i := range guildBlacklist {
		if guildBlacklist[i] == p.GuildID.String() {
			return
		}
	}
	var checkUser setting
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
	defer cancel()
	settingCollection.FindOne(ctx, bson.M{"id": userID}).Decode(&checkUser)
	if checkUser.Disable {
		return
	}

	//Adds user to the container if does not exist
	u := users.get(userID)
	if u == nil {
		users.add(userID)
		u = users.get(userID)
		u.createSettings()
	}

	//Goes through the activities to find new games to start tracking
	for i := range activities {
		if activities[i].Name != "Custom Status" {
			if !u.gameExists(activities[i].Name) {
				u.startPlaying(activities[i].Name)
			}
		}
	}

	//Checks to see if games are missing and therefore stopped playing.
	//playingGames returns a copy so currentGames is never ranged without
	//holding the user's mutex.
	for _, name := range u.playingGames() {
		var found bool
		for i := range activities {
			if activities[i].Name == name {
				found = true
			}
		}
		//Only called if the game is not found in the activities
		if !found {
			u.stopPlaying(name)
		}
	}
}

//avatarURLFor builds the profile URL handed to the image renderer. It is a
//variable so the end-to-end tests can point the renderer at a local avatar
//server instead of the Discord CDN.
var avatarURLFor = func(u discord.User) string { return u.AvatarURL() + "?size=256" }

func generateImage(guildID discord.GuildID, member *discord.Member) (string, string, error) {
	//Gets the member from the user and guild ID
	// member, err := bot.Member(guildID, member.User.ID)
	// if err != nil {
	// 	return "", "", err
	// }
	currentDir, _ := os.Getwd()

	//Makes sure path is clean if image generation failed previously
	os.RemoveAll(path.Join(os.TempDir(), member.User.ID.String()))

	image := imageGenerate{
		dir:        path.Join(os.TempDir(), member.User.ID.String()),
		staticDir:  path.Join(currentDir, "genImage", "Static"),
		profileURL: avatarURLFor(member.User),
		userID:     member.User.ID.String(),
		name:       member.User.Username,
	}
	//top 5 is returned so the bot can show the user that their top 5 games are
	top5, err := image.setup()
	if err != nil {
		return "", "", err
	}
	imgCaption := buildCaption(top5)

	imagePath, err := image.createImage()
	if err != nil {
		image.cleanup()
		return "", "", err
	}

	return imagePath, imgCaption, nil
}

func newInteraction(interaction *gateway.InteractionCreateEvent) {
	bot.RespondInteraction(interaction.ID, interaction.Token, api.InteractionResponse{Type: api.DeferredMessageInteractionWithSource})

	//Checks to see if the interaction is getuserstats: the option names the
	//target user, no option means the invoker's own stats.
	discordMember := interaction.Member
	if targetID, ok := interactionTargetUserID(interaction); ok {
		discordMember, _ = bot.Member(interaction.GuildID, targetID)
	}

	//Generates the image from the interaction
	imgPath, imgCaption, err := generateImage(interaction.GuildID, discordMember)
	if err != nil {
		log.Println("Error Generating UID: " + discordMember.User.ID.String())
		log.Println(err)
		bot.CreateInteractionFollowup(interaction.AppID, interaction.Token, api.InteractionResponseData{Content: option.NewNullableString("An error has occured. Please try again later.")})
		return
	}
	imgFile, _ := os.Open(imgPath)
	defer imgFile.Close()
	bot.CreateInteractionFollowup(interaction.AppID, interaction.Token, api.InteractionResponseData{Content: option.NewNullableString(imgCaption), Files: []sendpart.File{{Name: "Stats.png", Reader: imgFile}}})
}

//interactionTargetUserID returns the user picked by the command's optional
//first "user" option (getuserstats); ok is false when the command carries no
//option (the invoker's own stats) or the payload is not a command.
func interactionTargetUserID(interaction *gateway.InteractionCreateEvent) (discord.UserID, bool) {
	data, ok := interaction.Data.(*discord.CommandInteraction)
	if !ok || len(data.Options) == 0 {
		return 0, false
	}
	snow, err := data.Options[0].SnowflakeValue()
	if err != nil {
		return 0, false
	}
	return discord.UserID(snow), true
}
