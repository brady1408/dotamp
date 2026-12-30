package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"

	"github.com/brady1408/dotamp/internal/history"
	"github.com/brady1408/dotamp/internal/library"
	"github.com/brady1408/dotamp/internal/multi"
)

func TestPermissionTable(t *testing.T) {
	cases := []struct {
		cmd                  string
		dj, inChannel, alone bool
		want                 bool
	}{
		{"join", false, false, false, true},
		{"play", false, true, false, true}, {"play", false, false, false, false},
		{"queue", false, true, false, true}, {"np", false, true, false, true},
		{"skip", false, true, false, true},
		{"remove", false, true, false, true},
		{"pause", false, true, false, false}, {"pause", true, true, false, true},
		{"clear", false, true, false, false}, {"clear", true, false, false, true},
		{"autoplay", false, true, false, false}, {"autoplay", true, true, false, true},
		{"leave", false, true, false, false}, {"leave", false, true, true, true}, {"leave", true, false, false, true},
	}
	for _, c := range cases {
		if got := allowed(c.cmd, c.dj, c.inChannel, c.alone); got != c.want {
			t.Fatalf("%+v → %v", c, got)
		}
	}
}

func TestDJIsTheRoleOrTheOwner(t *testing.T) {
	name := func(id snowflake.ID) string {
		if id == 7 {
			return "DJ"
		}
		return "member"
	}
	if !isDJ([]snowflake.ID{3, 7}, name, "u1", "owner", "DJ") || !isDJ(nil, name, "owner", "owner", "DJ") {
		t.Fatal("role or owner must be DJ")
	}
	if !isDJ([]snowflake.ID{7}, func(snowflake.ID) string { return "x" }, "u1", "owner", "7") {
		t.Fatal("role by id")
	}
	if isDJ([]snowflake.ID{3}, name, "u1", "owner", "DJ") {
		t.Fatal("not a DJ")
	}
}

func TestConfigLoadsSecretsFromFilesAndGuardsTheAllowlist(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "discord-token"), []byte("tok\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "plex-token"), []byte("ptok\n"), 0o600)
	write := func(s string) string {
		p := filepath.Join(dir, "config.json")
		os.WriteFile(p, []byte(s), 0o600)
		return p
	}
	good := fmt.Sprintf(`{"discord_token_file":%q,"allow_guilds":["665728936340357130"],"owner_id":"1","dj_role":"DJ","plex":{"url":"http://p","token_file":%q},"history_dir":%q}`,
		filepath.Join(dir, "discord-token"), filepath.Join(dir, "plex-token"), dir)
	cfg, sec, err := loadConfig(write(good))
	if err != nil || sec.discord != "tok" || sec.plex != "ptok" || !cfg.autoplay() || cfg.idleLeave() != 5*time.Minute {
		t.Fatalf("%v %+v", err, cfg)
	}
	if !allowedGuild(cfg, 665728936340357130) || allowedGuild(cfg, 1) {
		t.Fatal("allowlist")
	}
	if _, _, err := loadConfig(write(`{"discord_token_file":"x","allow_guilds":[]}`)); err == nil {
		t.Fatal("an empty allowlist must be refused")
	}
	if _, _, err := loadConfig(write(`{"discord_token":"abc","allow_guilds":["1"]}`)); err == nil || !strings.Contains(err.Error(), "token") {
		t.Fatalf("an inline token must be refused: %v", err)
	}
	if _, _, err := loadConfig(write(`{"discord_token_file":"/nope","allow_guilds":["1"]}`)); err == nil {
		t.Fatal("a missing token file must be refused")
	}
}

func TestJoinRefusesWhenBusyElsewhere(t *testing.T) {
	if r, move := joinReply(10, "a-team", 11, 2); move || r.Text != "Busy in a-team; join there or wait" {
		t.Fatalf("%+v %v", r, move)
	}
	if _, move := joinReply(10, "a-team", 11, 0); !move {
		t.Fatal("must move from an empty channel")
	}
	if r, move := joinReply(0, "", 11, 0); !move || r.Text != "" {
		t.Fatalf("%+v %v", r, move)
	}
	if r, move := joinReply(11, "airwolf", 11, 1); move || r.Text != "Already playing in airwolf" {
		t.Fatalf("%+v %v", r, move)
	}
}

func TestGateRoutesRefusalsBeforeAnyDefer(t *testing.T) {
	cases := []struct {
		name     string
		in       gateIn
		refusal  string
		deferred bool
	}{
		{"dj play while idle", gateIn{cmd: "play", dj: true, userCh: 11}, "I'm not playing; use /join", false},
		{"queue while idle", gateIn{cmd: "queue", userCh: 11}, "I'm not playing; use /join", false},
		{"play elsewhere", gateIn{cmd: "play", roomCh: 10, roomName: "a-team", userCh: 11}, "Join a-team to request songs", false},
		{"pause non-dj", gateIn{cmd: "pause", roomCh: 10, userCh: 10}, "That's for the DJ role", false},
		{"leave non-dj idle", gateIn{cmd: "leave", userCh: 11}, "I'm not playing; use /join", false},
		{"join busy", gateIn{cmd: "join", roomCh: 10, roomName: "a-team", userCh: 11, listenersThere: 2}, "Busy in a-team; join there or wait", false},
		{"join no voice", gateIn{cmd: "join"}, "Join a voice channel first", false},
		{"join ok", gateIn{cmd: "join", userCh: 11}, "", true},
		{"skip", gateIn{cmd: "skip", roomCh: 10, userCh: 10}, "", true},
		{"leave dj", gateIn{cmd: "leave", dj: true, roomCh: 10, userCh: 10}, "", true},
		{"play", gateIn{cmd: "play", roomCh: 10, userCh: 10}, "", true},
		{"np", gateIn{cmd: "np", roomCh: 10, userCh: 10}, "", false},
	}
	for _, c := range cases {
		refusal, deferred := gate(c.in)
		if refusal != c.refusal || deferred != c.deferred {
			t.Fatalf("%s: got %q %v", c.name, refusal, deferred)
		}
	}
}

func TestListenIsOpenToAnyone(t *testing.T) {
	if !allowed("listen", false, false, false) {
		t.Fatal("/listen must be open to everyone in the server")
	}
	if refusal, deferred := gate(gateIn{cmd: "listen"}); refusal != "" || deferred {
		t.Fatalf("gate(listen) = %q %v", refusal, deferred)
	}
}

func TestWebConfigReadsTheSecretFromItsFile(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "discord-token"), []byte("tok\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "web-secret"), []byte("s3cret-s3cret-s3cret-s3cret-0000\n"), 0o600)
	p := filepath.Join(dir, "config.json")
	os.WriteFile(p, []byte(fmt.Sprintf(`{"discord_token_file":%q,"allow_guilds":["1"],"web":{"listen":":8097","base_url":"https://listen.bradycole.com","secret_file":%q}}`,
		filepath.Join(dir, "discord-token"), filepath.Join(dir, "web-secret"))), 0o600)
	cfg, sec, err := loadConfig(p)
	if err != nil || cfg.Web == nil || cfg.Web.BaseURL != "https://listen.bradycole.com" || string(sec.web) != "s3cret-s3cret-s3cret-s3cret-0000" {
		t.Fatalf("%v %+v", err, cfg.Web)
	}
	os.WriteFile(filepath.Join(dir, "web-secret"), []byte("short\n"), 0o600)
	if _, _, err := loadConfig(p); err == nil {
		t.Fatal("a short web secret must be refused")
	}
}

func TestWebConfigIsValidated(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "discord-token"), []byte("tok\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "web-secret"), []byte("s3cret-s3cret-s3cret-s3cret-0000\n"), 0o600)
	p := filepath.Join(dir, "config.json")
	try := func(guilds, web string) error {
		os.WriteFile(p, []byte(fmt.Sprintf(`{"discord_token_file":%q,"allow_guilds":%s,"web":%s}`, filepath.Join(dir, "discord-token"), guilds,
			strings.ReplaceAll(web, "SECRET", filepath.Join(dir, "web-secret")))), 0o600)
		_, _, err := loadConfig(p)
		return err
	}
	good := `{"listen":":8097","base_url":"https://listen.bradycole.com","secret_file":"SECRET"}`
	if err := try(`["1"]`, good); err != nil {
		t.Fatalf("good config refused: %v", err)
	}
	cases := map[string][2]string{
		"two guilds":  {`["1","2"]`, good},
		"no base_url": {`["1"]`, `{"listen":":8097","secret_file":"SECRET"}`},
		"http base":   {`["1"]`, `{"listen":":8097","base_url":"http://listen.bradycole.com","secret_file":"SECRET"}`},
		"no listen":   {`["1"]`, `{"base_url":"https://listen.bradycole.com","secret_file":"SECRET"}`},
	}
	for name, c := range cases {
		if err := try(c[0], c[1]); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}

func TestOnServersDropsAsksFromAServerTheBotLost(t *testing.T) {
	asks := map[string]history.Ask{
		"p:1":         {Mine: 1, Track: library.Track{ID: "p:1", Server: "p"}},
		"navidrome:2": {Others: 2, Track: library.Track{ID: "navidrome:2", Server: "navidrome"}},
	}
	got := onServers(asks, []multi.Server{{ID: "p"}})
	if len(got) != 1 || got["p:1"].Mine != 1 {
		t.Fatalf("asks = %+v", got)
	}
}
