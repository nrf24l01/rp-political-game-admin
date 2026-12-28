package domain

import (
	"encoding/json"
	"testing"
)

func battleData(t *testing.T, sides string, changes string) []byte {
	t.Helper()
	raw := `{"outcome":"partial","summary":"итог","sides":` + sides + `,"damage":[],"changes":` + changes + `,"caveats":[],"refs":["E1.1"]}`
	return []byte(raw)
}

func TestBattleRejectsExcessLosses13(t *testing.T) {
	pools := []Pool{{ID: "B1", Side: "B", Unit: "people", Max: intp(100)}, {ID: "A1", Side: "A", Unit: "people", Max: intp(200)}}
	allowed := Allowed{"E1.1": true}
	good := battleData(t,
		`[{"side":"A","achieved":[],"failed":[],"breakthroughs":[],"losses":[{"pool":"A1","category":"combat","unit":"people","min":0,"max":0,"basis":"нет контакта","refs":["E1.1"]}],"refs":["E1.1"]},
		  {"side":"B","achieved":[],"failed":[],"breakthroughs":[],"losses":[{"pool":"B1","category":"combat","unit":"people","min":90,"max":100,"basis":"оценка","refs":["E1.1"]}],"refs":["E1.1"]}]`, `[]`)
	if _, err := CheckBattle(good, pools, allowed, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{
		battleData(t, `[{"side":"A","achieved":[],"failed":[],"breakthroughs":[],"losses":[],"refs":["E1.1"]},
		  {"side":"B","achieved":[],"failed":[],"breakthroughs":[],"losses":[{"pool":"B1","category":"combat","unit":"people","min":100,"max":120,"basis":"оценка","refs":["E1.1"]}],"refs":["E1.1"]}]`, `[]`),
		battleData(t, `[{"side":"A","achieved":[],"failed":[],"breakthroughs":[],"losses":[],"refs":["E1.1"]},
		  {"side":"B","achieved":[],"failed":[],"breakthroughs":[],"losses":[{"pool":"B1","category":"combat","unit":"tanks","min":0,"max":1,"basis":"оценка","refs":["E1.1"]}],"refs":["E1.1"]}]`, `[]`),
	} {
		if _, err := CheckBattle(bad, pools, allowed, nil, nil, nil); err == nil {
			t.Fatal("accepted invalid battle")
		}
	}
}

func TestBattleDistinctSidesAndAssets26(t *testing.T) {
	pools := []Pool{{ID: "A1", Side: "A", Unit: "people", Max: intp(200)}}
	allowed := Allowed{"E1.1": true}
	assets := map[string]string{"F": "active", "Z": "active"}
	control := map[string]string{"R7": "B"}
	good := []byte(`{"outcome":"B","summary":"итог","sides":[
		{"side":"A","achieved":[],"failed":["закрепиться"],"breakthroughs":["временный прорыв"],"losses":[{"pool":"A1","category":"combat","unit":"people","min":null,"max":null,"basis":"нет данных","refs":["E1.1"]}],"refs":["E1.1"]},
		{"side":"B","achieved":["удержать"],"failed":[],"breakthroughs":[],"losses":[],"refs":["E1.1"]}],
		"damage":[{"owner":"A","asset":"F","state":"damaged","refs":["E1.1"]},{"owner":"B","asset":"Z","state":"disabled","refs":["E1.1"]}],
		"changes":[],"caveats":[],"refs":["E1.1"]}`)
	b, err := CheckBattle(good, pools, allowed, assets, control, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Damage) != 2 || b.Damage[0].State == "destroyed" {
		t.Fatal("damage collapsed into destruction")
	}
	badDamage := []byte(`{"outcome":"B","summary":"итог","sides":[
		{"side":"A","achieved":[],"failed":[],"breakthroughs":[],"losses":[],"refs":["E1.1"]},
		{"side":"B","achieved":[],"failed":[],"breakthroughs":[],"losses":[],"refs":["E1.1"]}],
		"damage":[{"owner":"A","asset":"F","state":"destroyed","refs":["E1.1"]}],"changes":[],"caveats":[],"refs":["E1.1"]}`)
	assets["F"] = "destroyed"
	if _, err := CheckBattle(badDamage, pools, allowed, assets, control, nil); err == nil {
		t.Fatal("destroyed asset destroyed twice")
	}
	badChange := []byte(`{"outcome":"A","summary":"итог","sides":[
		{"side":"A","achieved":[],"failed":[],"breakthroughs":[],"losses":[],"refs":["E1.1"]},
		{"side":"B","achieved":[],"failed":[],"breakthroughs":[],"losses":[],"refs":["E1.1"]}],
		"damage":[],"changes":[{"region":"R7","before":"A","after":"B","refs":["E1.1"]}],"caveats":[],"refs":["E1.1"]}`)
	if _, err := CheckBattle(badChange, pools, allowed, assets, control, nil); err == nil {
		t.Fatal("change before does not match world")
	}
}

func TestBattleInsufficientSide(t *testing.T) {
	pools := []Pool{{ID: "A1", Side: "A", Unit: "people", Max: intp(10)}}
	raw := battleData(t,
		`[{"side":"A","achieved":[],"failed":[],"breakthroughs":[],"losses":[],"refs":["E1.1"]},
		  {"side":"B","achieved":[],"failed":[],"breakthroughs":[],"losses":[],"refs":[]}]`, `[]`)
	var v map[string]any
	_ = json.Unmarshal(raw, &v)
	v["outcome"] = "insufficient"
	raw, _ = json.Marshal(v)
	if _, err := CheckBattle(raw, pools, Allowed{"E1.1": true}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	v["sides"].([]any)[1].(map[string]any)["losses"] = []any{map[string]any{"pool": "A1", "category": "combat", "unit": "people", "min": nil, "max": nil, "basis": "нет", "refs": []any{"E1.1"}}}
	raw, _ = json.Marshal(v)
	if _, err := CheckBattle(raw, pools, Allowed{"E1.1": true}, nil, nil, nil); err == nil {
		t.Fatal("insufficient side without refs made conclusions")
	}
}

func intp(v int) *int { return &v }
