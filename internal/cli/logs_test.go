package cli

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
)

func TestJournalArgs(t *testing.T) {
	for _, tc := range []struct {
		args   []string
		count  string
		follow bool
	}{
		{nil, "50", false},
		{[]string{"-n", "7", "-f"}, "7", true},
		{[]string{"--follow", "--lines", "0"}, "0", true},
		{[]string{"--lines=135"}, "135", false},
		{[]string{"-n", "008"}, "8", false},
	} {
		got, err := journalArgs("adventure-1", tc.args)
		want := []string{"--no-pager", "-u", "pylon-game@adventure-1.service",
			"-n", tc.count, "-o", "json", "--output-fields=MESSAGE"}
		if tc.follow {
			want = append(want, "-f")
		}
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%q produced %q, %v", tc.args, got, err)
		}
	}
}

func TestLogsRejectUnsafeArguments(t *testing.T) {
	for _, id := range []string{"", "-u", "a*", "a.service", "a@b", "a\n", "../other", "x\x1b[2J", strings.Repeat("a", 64)} {
		if _, err := journalArgs(id, nil); err == nil {
			t.Errorf("accepted server %q", id)
		}
	}
	for _, args := range [][]string{{"-n"}, {"--lines", "-1"}, {"--lines=all"}, {"-u", "other.service"}, {"--", "extra"}, {"--\x1b[2J"}} {
		if _, err := journalArgs("duels-1", args); err == nil || strings.Contains(err.Error(), "\x1b") {
			t.Errorf("unsafe flags %q produced %v", args, err)
		}
	}
}

func TestLogsHelp(t *testing.T) {
	for _, help := range []string{"-h", "--help"} {
		var out, errOut strings.Builder
		err := runLogs(context.Background(), "arenas-2", []string{help}, &out, &errOut)
		if err != nil || !strings.Contains(out.String(), "--follow") || !strings.Contains(out.String(), "--lines") || errOut.Len() > 0 {
			t.Errorf("help produced %q, %q, %v", out.String(), errOut.String(), err)
		}
	}
}

func TestJournalHidesPrivateDataAndPolling(t *testing.T) {
	for _, line := range []string{
		"[tML]: Parsed Launch Parameters: -server -pass test",
		"dotnet tModLoader.dll -official /etc/pylon/keys/game",
		"reading /pylon/keys/game",
		"reading /pylon/secrets/game",
		"reading /pylon/config/official/shared.txt",
		"reading /pylon/backend/secret/admin_steam_ids.txt",
		"Authorization: Bearer test",
		"client accessToken=test",
		"client_secret: test",
		"Steam API key: test",
		"ServerPassword: test",
		"p\x1b[31massword=test",
		"password=test\nworld=Adventure_2",
		"[tML]: Server Config: {\"name\":\"test\"}",
		"[tML]: {\"StartItems\":[]}",
		"    \"SteamID\": \"test\",",
		"maxplayers=16",
		"[Main Thread/DEBUG] [Web]: GET /live/v1/commands",
		"[DEBUG] HTTP polling",
	} {
		if got := journalMessage(line); got != "" {
			t.Errorf("log filter exposed %q", got)
		}
	}
}

func TestJournalShowsSafeText(t *testing.T) {
	input := `{"MESSAGE":"\u001b[32mServer started\u001b[0m","__REALTIME_TIMESTAMP":"1000000","_CMDLINE":"-pass ignored"}
{"MESSAGE":"[WARN] HTTP request failed"}
{"MESSAGE":"[DEBUG] Generating chests"}
{"MESSAGE":"Café\u0007\u202e\nspawn\r\nready"}
{"MESSAGE":[1,2,3]}
{"MESSAGE":null}
{"MESSAGE":"password=private"}
`
	var out strings.Builder
	if err := writeJournal(strings.NewReader(input), &out); err != nil {
		t.Fatal(err)
	}
	const want = "1970-01-01T00:00:01Z Server started\n[WARN] HTTP request failed\n[DEBUG] Generating chests\nCafé spawn  ready\n"
	if got := out.String(); got != want {
		t.Fatalf("unexpected journal output %q", got)
	}
}

func TestJournalReadAndWriteErrors(t *testing.T) {
	if err := writeJournal(strings.NewReader("unparsed password=private"), io.Discard); err == nil || strings.Contains(err.Error(), "private") {
		t.Fatalf("invalid record error %v", err)
	}
	r, w := io.Pipe()
	r.Close()
	defer w.Close()
	if err := writeJournal(strings.NewReader(`{"MESSAGE":"Loading"}`), w); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("lost output error %v", err)
	}
}
