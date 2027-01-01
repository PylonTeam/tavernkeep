package main

func (a matchAwards) arenas(m *Match, p *Player) error {
	// Sandbox reports have boss 0 and must not grant match achievements.
	if m.Boss == nil || *m.Boss <= 0 {
		return nil
	}

	if p.Kills > 0 {
		if err := a.add("kill_1", uint32(p.Kills)); err != nil {
			return err
		}
	}

	if p.BossDamage != nil && *p.BossDamage > 0 {
		if err := a.add("boss_damage_100000", min(*p.BossDamage, 100000)); err != nil {
			return err
		}
	}

	if !p.Winner {
		return nil
	}

	if err := a.wins(); err != nil {
		return err
	}

	if p.Kills >= 3 {
		if err := a.add("win_with_3_kills", 1); err != nil {
			return err
		}
	}

	const planteraNPCID = 262
	if *m.Boss == planteraNPCID {
		if err := a.add("win_plantera", 1); err != nil {
			return err
		}
	}

	return nil
}
