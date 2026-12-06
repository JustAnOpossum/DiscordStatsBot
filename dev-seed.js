// dev-seed.js — seeds fake accumulated playtime for one user into the dev
// database so /getstats has something to render without waiting for real
// presence hours. Idempotent: stat rows are overwritten with the seed
// values; the settings doc is only created if missing (keeps your real
// settings).
//
// Usage (with the compose stack up; find the mongo container name via
// `podman ps --format '{{.Names}}'`):
//
//   USER_ID=123456789012345678   # your Discord user ID (Developer Mode -> right-click -> Copy ID)
//   sed "s/__USER_ID__/$USER_ID/" dev-seed.js | \
//     podman exec -i <mongo-container-name> mongosh --quiet statbot
//
// Field names are lowercase because the Go driver marshals the db.go structs
// with lowercased keys — keep them that way here.

const USER_ID = "__USER_ID__";

//Validated by shape rather than comparing against the placeholder, because
//the sed substitution rewrites every occurrence of the token, including one
//written literally in a comparison here.
if (!/^[0-9]{5,25}$/.test(USER_ID)) {
  print("USER_ID is unsubstituted or not numeric: pipe this file through sed, see header.");
  quit(1);
}

//Five timed games fill the top-5 graph; the hidden one exercises the
//hide/show settings menu instead (and must NOT show up in the top 5).
const GAMES = [
  { game: "Factorio", hours: 120 },
  { game: "Elden Ring", hours: 80 },
  { game: "Half-Life 3", hours: 45 },
  { game: "Celeste", hours: 30 },
  { game: "Stardew Valley", hours: 12 },
  { game: "Hidden Game", hours: 999, ignore: true },
];

for (const g of GAMES) {
  db.gamestats.updateOne(
    { id: USER_ID, game: g.game },
    { $set: { hours: g.hours, ignore: g.ignore === true } },
    { upsert: true }
  );
}

db.settings.updateOne(
  { id: USER_ID },
  { $setOnInsert: { graphtype: "bar", mentionforstats: true, disable: false } },
  { upsert: true }
);

//gameicons is deliberately left empty: the bot fetches covers live from
//IGDB while generating the image (needs the TWITCH_* credentials).

print("Seeded user " + USER_ID + ":");
db.gamestats.find({ id: USER_ID }).forEach(function (d) {
  print("  " + d.game + " = " + d.hours + "h" + (d.ignore ? " (hidden)" : ""));
});
