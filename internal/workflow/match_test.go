package workflow

import "testing"

func TestPhraseMatching(t *testing.T) {
	const summon, stop = "#autobot", "#autobot? ignore"
	for _, c := range []struct {
		text           string
		summons, stops bool
	}{
		{"#autobot please review", true, false},
		{"Hey #AutoBot, take a look", true, false},
		{"#autobot: ignore", false, true},
		{"#AUTOBOT- Ignore this one", false, true},
		{"#autobots are great", false, false},              // only as a whole word
		{"x#autobot", true, false},                         // "#" starts the phrase, so nothing is needed before it
		{"#autobot ignore", false, true},                   // ? may also stand for no character
		{"#autobot review\n#autobot: ignore", false, true}, // a stop anywhere wins
	} {
		if got := Summons(c.text, summon, stop); got != c.summons {
			t.Errorf("Summons(%q) = %v", c.text, got)
		}
		if got := Stops(c.text, stop); got != c.stops {
			t.Errorf("Stops(%q) = %v", c.text, got)
		}
	}
	// The stop tag's own text is not also a summons, and * spans words but not lines.
	if Summons("#autobot ignore", "#autobot", "#autobot ignore") {
		t.Error("a stop tag counted as a summons")
	}
	if !Stops("autobot, please ignore this", "autobot*ignore") || Stops("autobot\nignore", "autobot*ignore") {
		t.Error("* matching")
	}
	// Literal regexp characters in a phrase are just characters.
	if !Summons("ping (bot) now", "(bot)", "stop") || Summons("ping bot now", "(bot)", "stop") {
		t.Error("special characters")
	}
	// A tag that matches the summon phrase itself would make every summons an opt-out: Summons says no.
	if Summons("#autobot ignore-me", "#autobot ignore-me", "#autobot ignore*") {
		t.Error("a summons that is also an opt-out summoned")
	}
}

func TestSuperSummonHandle(t *testing.T) {
	for _, tc := range []struct {
		phrase, login, want string
	}{
		{"@flare-autobot", "flare-autobot", "@flare-autobot"},
		{"@autobot review", "flare-autobot", "@autobot"},
		{"#autobot*", "flare-autobot", "#autobot"},
		{"", "flare-autobot", "@flare-autobot"},
		{"", "@flare-autobot", "@flare-autobot"},
		{"", "", ""},
	} {
		if got := SuperSummonHandle(tc.phrase, tc.login); got != tc.want {
			t.Errorf("SuperSummonHandle(%q, %q) = %q, want %q", tc.phrase, tc.login, got, tc.want)
		}
	}
}

func TestSuperSummons(t *testing.T) {
	const handle, stop = "@flare-autobot", "#autobot:ignore"

	shouldMatch := []string{
		"@flare-autobot:super",
		"@flare-autobot: super",
		"@FLARE-AUTOBOT:SUPER",
		"@flare-autobot super",
		"@flare-autobot, super",
		"@flare-autobot super!",
		"@flare-autobot super.",
		"@flare-autobot super please",
		"@flare-autobot super on this commit",
		"@flare-autobot/super",
		"@flare-autobot-super",
		"@flare-autobot --super",
		"@flare-autobot=super",
		"@flare-autobot::super",
		"@flare-autobot -> super",
		"@flare-autobot:super please double check the CUDA guard",
		"@flare-autobot super-review",
		"@flare-autobot super_review",
		"@flare-autobot super review",
		"@flare-autobot superagent",
		"@flare-autobot super-agent",
		"@flare-autobot super agent",
		"@flare-autobot super agent review",
		"@flare-autobot please run a super review",
		"@flare-autobot can you do a super-agent review?",
		"@flare-autobot run super",
		"@flare-autobot please super",
		"@flare-autobot escalate to super",
		"Pushed a fix for the race.\n@flare-autobot super",
		"Please take a second look (`@flare-autobot:super`).",
		"Try `@flare-autobot super` on this PR.",
	}
	for _, text := range shouldMatch {
		if !SuperSummons(text, handle, stop) {
			t.Errorf("SuperSummons(%q) = false, want true", text)
		}
	}

	shouldNotMatch := []string{
		"@flare-autobot",
		"@flare-autobot review",
		"@flare-autobot please re-review",
		"@flare-autobot super helpful, thanks!",
		"@flare-autobot super clean review",
		"@flare-autobot thanks, this was super helpful",
		"@flare-autobot please supersede #123",
		"@flare-autobot pushed fixes\n\nThis is a super nice improvement.",
		"> Want a frontier second opinion? Reply @flare-autobot super to escalate.",
		"```\n@flare-autobot:super\n```",
		"~~~\n@flare-autobot super\n~~~",
		"email me at foo@flare-autobot:super",
		"@flare-autobot:super #autobot:ignore",
		"@flare-autobot super\n#autobot:ignore",
	}
	for _, text := range shouldNotMatch {
		if SuperSummons(text, handle, stop) {
			t.Errorf("SuperSummons(%q) = true, want false", text)
		}
	}
}
