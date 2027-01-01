package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestPublicPortraits(t *testing.T) {
	conn := arenasTestDB(t)
	arenasTestExec(t, conn, `INSERT INTO profile
		(id, gems, gender, clothing_style, hair_style, hair_color, skin_color, eye_color,
		shirt_color, under_shirt_color, pants_color, shoe_color) VALUES
		('76561198000000000', 413, 0, 0, 0, 4294967295, 0, 10, 0, 0, 0, 0),
		('76561198000000001', 172, 1, 5, 61, 20, 30, 40, 0, 0, 0, 0);`)
	r := gin.New()
	r.GET("/portraits/:v", corsPublic, requireVersionHandler, portraitsHandler)
	get := func(query string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/portraits/"+query, nil))
		return w
	}
	const id = "76561198000000000"
	w := get("v1?ids=" + id + "%2C76561198000000001,76561198000000002," + id)
	var data map[string]map[string]uint32
	if w.Code != 200 || w.Header().Get("Access-Control-Allow-Origin") != webOrigin ||
		json.Unmarshal(w.Body.Bytes(), &data) != nil || len(data) != 2 || len(data[id]) != 6 ||
		data[id]["hairColor"] != 4294967295 || data["76561198000000001"]["hairStyle"] != 61 {
		t.Fatalf("unexpected portrait response %d: %s", w.Code, w.Body)
	}
	for _, key := range []string{"gender", "clothingStyle", "hairStyle", "hairColor", "skinColor", "eyeColor"} {
		if _, ok := data[id][key]; !ok {
			t.Errorf("missing %s", key)
		}
	}
	if w := get("v1?ids=76561198000000002"); w.Code != 200 || w.Body.String() != "{}" {
		t.Fatalf("missing portrait: %d %s", w.Code, w.Body)
	}
	if get("v1?ids="+strings.Repeat(id+",", 99)+id).Code != 200 {
		t.Error("valid batch of 100 rejected")
	}
	for _, q := range []string{"v1", "v2?ids=" + id, "v1?ids=", "v1?ids=" + id + ",", "v1?ids=123",
		"v1?ids=76561197960265728", "v1?ids=87654321012345678", "v1?ids=" + id + "&ids=" + id,
		"v1?ids=" + id + "&all=1", "v1?ids=" + strings.Repeat(id+",", 100) + id} {
		if get(q).Code != 400 {
			t.Errorf("accepted invalid request %s", q)
		}
	}
}
