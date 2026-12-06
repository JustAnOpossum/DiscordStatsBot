package main

import (
	"bytes"
	"image"
	"image/png"
	"io/ioutil"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/generaltso/vibrant"
)

//The image drawing itself runs through ImageMagick and is exercised by
//end-to-end runs; these tests cover the module's pure logic: the color
//fallbacks, avatar fetching and the chart builders.

func pngBytes(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestGetMissingColorsWithoutSwatches(t *testing.T) {
	colors := getMissingColors(map[string]*vibrant.Swatch{})
	if colors.Main != vibrant.Color(0) || colors.Secondary != vibrant.Color(0) {
		t.Errorf("no swatches should yield zero colors, got %+v", colors)
	}
}

func TestGetMissingColorsWithSingleSwatch(t *testing.T) {
	only := vibrant.Color(0x123456)
	colors := getMissingColors(map[string]*vibrant.Swatch{"Vibrant": {Color: only}})
	if colors.Main != vibrant.Color(0) {
		t.Error("a lone swatch should not fill in Main")
	}
	if colors.Secondary != only {
		t.Error("a lone swatch should become Secondary")
	}
}

func TestGetMissingColorsWithTwoSwatches(t *testing.T) {
	a := vibrant.Color(0x112233)
	b := vibrant.Color(0x445566)
	colors := getMissingColors(map[string]*vibrant.Swatch{
		"Vibrant":   {Color: a},
		"DarkMuted": {Color: b},
	})
	//The two entries are picked from map iteration order, so either may
	//land in either slot, but both must be used and stay distinct.
	if (colors.Main == a && colors.Secondary == b) || (colors.Main == b && colors.Secondary == a) {
		return
	}
	t.Errorf("expected the two swatch colors in either order, got %+v", colors)
}

func TestLoadDiscordAvatar(t *testing.T) {
	imgBytes := pngBytes(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/avatar.png":
			w.Write(imgBytes)
		case "/notimage.png":
			w.Write([]byte("this is not an image"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	if img := loadDiscordAvatar(server.URL + "/avatar.png"); img == nil || *img == nil {
		t.Error("a served image should load")
	}
	if img := loadDiscordAvatar(server.URL + "/missing.png"); img != nil {
		t.Error("a 404 should load nothing (caller falls back to avatarError.png)")
	}
	if img := loadDiscordAvatar(server.URL + "/notimage.png"); img != nil {
		t.Error("a non-image body should load nothing")
	}
	//Nothing listens on port 1 on localhost: the request must fail fast.
	if img := loadDiscordAvatar("http://127.0.0.1:1/avatar.png"); img != nil {
		t.Error("an unreachable host should load nothing")
	}
}

func TestCreateBarChartWithoutGames(t *testing.T) {
	buf, err := createBarChart(nil, returnedColors{})
	if err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 0 {
		t.Error("no games should render an empty buffer, not a chart")
	}
}

func TestCreatePieChartWithoutGames(t *testing.T) {
	buf, err := createPieChart(nil)
	if err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 0 {
		t.Error("no games should render an empty buffer, not a chart")
	}
}

func TestCreateBarChartRendersPNG(t *testing.T) {
	games := []gameInfo{
		{Name: "A", Hours: 3, Colors: returnedColors{Main: vibrant.Color(0x223344)}},
		{Name: "B", Hours: 1, Colors: returnedColors{Main: vibrant.Color(0x667788)}},
	}
	buf, err := createBarChart(games, returnedColors{Secondary: vibrant.Color(0x556677)})
	if err != nil {
		t.Fatal(err)
	}
	out, err := ioutil.ReadAll(buf)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) < 8 || !bytes.Equal(out[:4], []byte{0x89, 'P', 'N', 'G'}) {
		t.Errorf("bar chart should render PNG bytes, got %d bytes", len(out))
	}
	//The bar widths table is indexed by game count; the one-to-five range
	//the bot can produce must all render.
	for n := 1; n <= 5; n++ {
		many := make([]gameInfo, n)
		for i := range many {
			many[i] = gameInfo{Name: "g", Hours: float64(n - i), Colors: returnedColors{Main: vibrant.Color(0x112233)}}
		}
		if _, err := createBarChart(many, returnedColors{}); err != nil {
			t.Errorf("rendering %d bars failed: %v", n, err)
		}
	}
}

func TestCreatePieChartRendersPNG(t *testing.T) {
	games := []gameInfo{
		{Name: "A", Hours: 3, Colors: returnedColors{Main: vibrant.Color(0x223344)}},
		{Name: "B", Hours: 1, Colors: returnedColors{Main: vibrant.Color(0x667788)}},
	}
	buf, err := createPieChart(games)
	if err != nil {
		t.Fatal(err)
	}
	out, err := ioutil.ReadAll(buf)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) < 8 || !bytes.Equal(out[:4], []byte{0x89, 'P', 'N', 'G'}) {
		t.Error("pie chart should render PNG bytes")
	}
}
