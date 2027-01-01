package main

import (
	"maps"
	"testing"
)

func TestAdventureMatchAwards(t *testing.T) {
	conn := arenasTestDB(t)
	arenasTestExec(t, conn, `INSERT INTO achievement_def(name,game_mode,target,reward) VALUES
		('win_1','pvpa',1,10),('win_5','pvpa',5,10),('win_25','pvpa',25,10),('win_50','pvpa',50,10),
		('kill_1','pvpa',1,10),('kill_one_match_50','pvpa',50,10),('kill_one_match_100','pvpa',100,10),
		('most_kills_in_match','pvpa',1,10);
		INSERT INTO achievement(name,game_mode,id,progress,claimed,claimed_at) VALUES
		('win_5','pvpa',?,2,10,100)`, arenasTestPlayer)
	m := Match{GameMode: "pvpa", Players: map[uint64]Player{
		arenasTestPlayer: {Winner: true, Kills: 0}, 2: {Kills: -1},
	}}
	if err := arenasTestMatch(t, conn, m); err != nil {
		t.Fatal(err)
	}
	want := map[string]uint32{"pvpa/win_1": 1, "pvpa/win_5": 2, "pvpa/win_25": 1, "pvpa/win_50": 1}
	if got := arenasTestProgress(t, conn); !maps.Equal(got, want) {
		t.Fatalf("win without kills: got %v, want %v", got, want)
	}

	m.Players = map[uint64]Player{
		arenasTestPlayer: {Kills: 50}, 2: {Kills: 50}, 3: {Kills: 49},
	}
	if err := arenasTestMatch(t, conn, m); err != nil {
		t.Fatal(err)
	}
	want["pvpa/kill_1"], want["pvpa/kill_one_match_50"], want["pvpa/most_kills_in_match"] = 1, 50, 1
	if got := arenasTestProgress(t, conn); !maps.Equal(got, want) {
		t.Fatalf("loser tied for most kills: got %v, want %v", got, want)
	}
	var others string
	if err := conn.QueryRow(`SELECT group_concat(id) FROM achievement
		WHERE name='most_kills_in_match' AND id<>?`, arenasTestPlayer).Scan(&others); err != nil || others != "2" {
		t.Fatalf("other leaders = %q, want player 2 only, err = %v", others, err)
	}
	m.Players = map[uint64]Player{arenasTestPlayer: {Kills: 100}}
	if err := arenasTestMatch(t, conn, m); err != nil {
		t.Fatal(err)
	}
	want["pvpa/kill_one_match_100"] = 100
	if got := arenasTestProgress(t, conn); !maps.Equal(got, want) {
		t.Fatalf("100 kills: got %v, want %v", got, want)
	}
}
