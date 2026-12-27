package main

import (
	"reflect"
	"testing"
)

func TestFilteredHistoryPreservesOpponentsAndRounds(t *testing.T) {
	conn := arenasTestDB(t)
	arenasTestExec(t, conn, `INSERT INTO match(id, start, end, game_mode, official_identity_subject, official_identity_fingerprint)
   VALUES (1,1,2,'pvpa','a','b'), (2,3,4,'ctg','a','b'), (3,5,6,'ctg','a','b');
   INSERT INTO match_player(match_id, id, name, team, kills, deaths, winner) VALUES
   (1,11,'Bob',1,5,0,1), (1,22,'Alice',3,0,5,0), (2,11,'Bob',1,3,1,1),
   (2,33,'Gem',3,1,0,1), (3,33,'Gem',1,1,0,1), (99,11,'Orphan',1,1,0,1);
   INSERT INTO match_player_stat(match_id,id,key,value) VALUES (2,33,'assists',9);
   INSERT INTO match_team(match_id,team) VALUES (1,1),(1,3),(2,1),(2,3),(3,1);
   INSERT INTO match_team_boss(match_id,team,id,first_blood) VALUES(1,1,2,1),(1,1,4,0);
   INSERT INTO match_team_round(match_id,team,"index",gem_captures) VALUES (2,3,3,2),(2,3,0,1);
   INSERT INTO match_player_round(match_id,id,"index",gem_captures) VALUES (2,33,1,3),(2,33,3,5);`)
	id := uint64(11)
	matches, err := loadMatches(t.Context(), nil, &id)
	if err != nil || len(matches) != 2 || matches[0].ID != 1 || matches[1].ID != 2 {
		t.Fatalf("wrong player history: %+v, %v", matches, err)
	}
	if !reflect.DeepEqual(matches[0].Teams[1].Bosses, []int16{4, 2}) || matches[0].Players[22].Name != "Alice" {
		t.Fatal("missing boss kills or opponents")
	}
	mode := "ctg"
	matches, err = loadMatches(t.Context(), &mode, &id)
	if err != nil || len(matches) != 1 || matches[0].ID != 2 {
		t.Fatalf("wrong mode filter: %+v, %v", matches, err)
	}
	m := matches[0]
	if len(m.Teams) != 4 || m.Teams[2] != nil || !reflect.DeepEqual(m.Teams[3].GemCaptures, []uint32{1, 0, 0, 2}) {
		t.Fatalf("incorrect sparse team rounds: %+v", m.Teams)
	}
	if opponent := m.Players[33]; opponent.Stats["assists"] != 9 || !reflect.DeepEqual(opponent.GemCaptures, []uint32{0, 3, 0, 5}) {
		t.Fatalf("incorrect opponent rounds: %+v", opponent)
	}
}
