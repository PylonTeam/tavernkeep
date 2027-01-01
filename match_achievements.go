package main

import (
	"database/sql"
	"errors"
)

func progressAchievementsViaMatch(tx *sql.Tx, m *Match) error {
	if m.GameMode != "arenas" && m.GameMode != "pvpa" {
		return nil
	}

	ctx := achievementStatements(tx)
	var mostKills int32
	for id, p := range m.Players {
		awards := matchAwards{ctx, m.GameMode, id}
		if m.GameMode == "arenas" {
			if err := awards.arenas(m, &p); err != nil {
				return err
			}
			continue
		}
		if err := awards.adventure(&p); err != nil {
			return err
		}
		mostKills = max(mostKills, p.Kills)
	}

	// Every player tied for a positive Adventure high score gets credit.
	if mostKills == 0 {
		return nil
	}
	for id, p := range m.Players {
		if p.Kills != mostKills {
			continue
		}
		awards := matchAwards{ctx, m.GameMode, id}
		if err := awards.add("most_kills_in_match", 1); err != nil {
			return err
		}
	}
	return nil
}

type matchAwards struct {
	ctx  *achievementProgressContext
	mode string
	id   uint64
}

func (a matchAwards) add(name string, delta uint32) error {
	_, err := progressAchievement(a.ctx, a.id, AchievementRef{Name: name, GameMode: a.mode}, &delta, false)
	if errors.Is(err, ErrAchievementAlreadyClaimed) {
		return nil
	}
	return err
}

func (a matchAwards) wins() error {
	for _, name := range []string{"win_1", "win_5", "win_25", "win_50"} {
		if err := a.add(name, 1); err != nil {
			return err
		}
	}
	return nil
}

func (a matchAwards) adventure(p *Player) error {
	for _, rule := range []struct {
		kills int32
		name  string
	}{
		{1, "kill_1"},
		{50, "kill_one_match_50"},
		{100, "kill_one_match_100"},
	} {
		if p.Kills >= rule.kills {
			if err := a.add(rule.name, uint32(p.Kills)); err != nil {
				return err
			}
		}
	}
	if p.Winner {
		return a.wins()
	}
	return nil
}
