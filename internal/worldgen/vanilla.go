package worldgen

// Unmodded generation has no reporter. Its two percentages are rounded to
// tenths, so several short passes can fit the same sample. Publish the entire
// possible range, never a made-up exact index based on a localized message.
func (p *Progress) locateVanillaPass() {
	p.Passes = vanillaNames
	// End() resets the current value after the final weighted pass.
	// A rounded overall of 100 alone can still be mid-cleanup.
	if p.Overall == 100 && p.Current == 0 {
		p.finish("Saving world…")
		return
	}
	first := p.PassNumber
	p.PassNumber, p.PassRangeEnd = 0, 0
	var before float64
	for i, pass := range vanillaSchedule {
		weight := float64(pass.weight)
		// TotalProgress = (weight completed + current fraction * weight) / total.
		low := (100*before + max(0, p.Current-0.05)*weight) / vanillaWeight
		high := (100*before + min(100, p.Current+0.05)*weight) / vanillaWeight
		if low > p.Overall+0.05 {
			break
		}
		if i+1 >= first && high >= p.Overall-0.05 {
			if p.PassNumber == 0 {
				p.PassNumber = i + 1
			}
			p.PassRangeEnd = i + 1
		}
		before += weight
	}
}

var vanillaNames, vanillaWeight = func() ([]string, float64) {
	names := make([]string, len(vanillaSchedule))
	var total float64
	for i, pass := range vanillaSchedule {
		names[i] = pass.name
		total += float64(pass.weight)
	}
	return names, total
}()

// Terraria 1.4.4.9, tModLoader 2026.10.3.1. WorldGen.AddGenPasses registration
// order and PassLegacy weights (including explicit weights and default 1).
// Recheck on game upgrades. AtlasGen changes both, so never use this for packs.
var vanillaSchedule = [...]struct {
	name   string
	weight float32
}{
	{"Reset", 0.9667},
	{"Terrain", 449.3722},
	{"Dunes", 239.7913},
	{"Ocean Sand", 10.4129},
	{"Sand Patches", 452.6755},
	{"Tunnels", 4.3622},
	{"Mount Caves", 49.9993},
	{"Dirt Wall Backgrounds", 328.7817},
	{"Rocks In Dirt", 1537.4661},
	{"Dirt In Rocks", 1515.2301},
	{"Clay", 314.8327},
	{"Small Holes", 2955.9258},
	{"Dirt Layer Caves", 238.2545},
	{"Rock Layer Caves", 2708.3958},
	{"Surface Caves", 42.3857},
	{"Wavy Caves", 1},
	{"Generate Ice Biome", 100.005},
	{"Grass", 29.7885},
	{"Jungle", 10154.652},
	{"Mud Caves To Grass", 3319.761},
	{"Full Desert", 9730.408},
	{"Floating Islands", 1364.3461},
	{"Mushroom Patches", 743.7686},
	{"Marble", 5358.8843},
	{"Granite", 2142.6638},
	{"Dirt To Mud", 351.3519},
	{"Silt", 211.84},
	{"Shinies", 237.4298},
	{"Webs", 50.6646},
	{"Underworld", 8936.494},
	{"Corruption", 1094.237},
	{"Lakes", 12.1766},
	{"Dungeon", 477.1963},
	{"Slush", 55.1857},
	{"Mountain Caves", 11.4819},
	{"Beaches", 7.8287},
	{"Gems", 895.426},
	{"Gravitating Sand", 933.5295},
	{"Create Ocean Caves", 1},
	{"Shimmer", 1},
	{"Clean Up Dirt", 697.0276},
	{"Pyramids", 6.6884},
	{"Dirt Rock Wall Runner", 24.7648},
	{"Living Trees", 4.937},
	{"Wood Tree Walls", 76.8709},
	{"Altars", 72.6607},
	{"Wet Jungle", 23.492},
	{"Jungle Temple", 595.8422},
	{"Hives", 371.392},
	{"Jungle Chests", 0.5896},
	{"Settle Liquids", 9398.525},
	{"Remove Water From Sand", 22.0898},
	{"Oasis", 1},
	{"Shell Piles", 1},
	{"Smooth World", 5841.608},
	{"Waterfalls", 4118.666},
	{"Ice", 163.0777},
	{"Wall Variety", 5264.0215},
	{"Life Crystals", 2.7582},
	{"Statues", 64.5737},
	{"Buried Chests", 1102.5532},
	{"Surface Chests", 12.8337},
	{"Jungle Chests Placement", 1.3546},
	{"Water Chests", 12.5981},
	{"Spider Caves", 475.4143},
	{"Gem Caves", 36.0143},
	{"Moss", 655.8314},
	{"Temple", 5.6917},
	{"Cave Walls", 1},
	{"Jungle Trees", 817.2459},
	{"Floating Island Houses", 1.5022},
	{"Quick Cleanup", 1374.467},
	{"Pots", 1638.6091},
	{"Hellforge", 2.8645},
	{"Spreading Grass", 127.7581},
	{"Surface Ore and Stone", 1},
	{"Place Fallen Log", 17.3377},
	{"Traps", 562.9085},
	{"Piles", 288.3675},
	{"Spawn Point", 0.012},
	{"Grass Wall", 604.9992},
	{"Guide", 0.016},
	{"Sunflowers", 4.1757},
	{"Planting Trees", 325.0993},
	{"Herbs", 120.1871},
	{"Dye Plants", 226.6394},
	{"Webs And Honey", 608.9524},
	{"Weeds", 187.9759},
	{"Glowing Mushrooms and Jungle Plants", 1},
	{"Jungle Plants", 1295.0378},
	{"Vines", 1132.5549},
	{"Flowers", 16.7723},
	{"Mushrooms", 0.2294},
	{"Gems In Ice Biome", 10.3092},
	{"Random Gems", 18.4925},
	{"Moss Grass", 687.742},
	{"Muds Walls In Jungle", 89.7739},
	{"Larva", 0.2074},
	{"Settle Liquids Again", 7073.647},
	{"Cactus, Palm Trees, & Coral", 1},
	{"Tile Cleanup", 1896.7603},
	{"Lihzahrd Altars", 0.0071},
	{"Micro Biomes", 3547.4304},
	{"Water Plants", 1},
	{"Stalac", 1180.9058},
	{"Remove Broken Traps", 1293.4247},
	{"Final Cleanup", 2080.294},
}
