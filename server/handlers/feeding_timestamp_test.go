package handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"aspirant-online/server/data_models"

	"github.com/gin-gonic/gin"
	"github.com/jinzhu/gorm"
	_ "github.com/jinzhu/gorm/dialects/sqlite"
)

// system_3 #13151 (design c82438, ruling 2): a meal is never stored without a
// time. An empty, blank or unparseable timestamp gets 400 and writes nothing;
// the page's own datetime-local value and RFC 3339 are taken.
func feedingTestDB(t *testing.T) *gorm.DB {
	db, err := gorm.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	db.AutoMigrate(&data_models.LuddeFeedingTime{})
	t.Cleanup(func() { db.Close() })
	return db
}

func postFeeding(t *testing.T, db *gorm.DB, body map[string]string) int {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("db", db); c.Next() })
	r.POST("/data_models/ludde_feeding_times", AddFeedingTimeHandler)
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", "/data_models/ludde_feeding_times", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code
}

func feedingRows(t *testing.T, db *gorm.DB) int {
	var n int
	if err := db.Model(&data_models.LuddeFeedingTime{}).Count(&n).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

func TestAddFeedingTime_RefusesAMealWithNoTime(t *testing.T) {
	for _, ts := range []string{"", "   ", "not a date", "2026-12-02", "2026-12-02T", "2026-12-02T08", "2026-13-02T08:30"} {
		db := feedingTestDB(t)
		if code := postFeeding(t, db, map[string]string{"timestamp": ts, "comment": "x"}); code != http.StatusBadRequest {
			t.Errorf("timestamp %q: got %d, want 400", ts, code)
		}
		if n := feedingRows(t, db); n != 0 {
			t.Errorf("timestamp %q: %d rows written, want 0", ts, n)
		}
	}
	// No timestamp key at all is the same as an empty one.
	db := feedingTestDB(t)
	if code := postFeeding(t, db, map[string]string{"comment": "x"}); code != http.StatusBadRequest {
		t.Errorf("no timestamp: got %d, want 400", code)
	}
	if n := feedingRows(t, db); n != 0 {
		t.Errorf("no timestamp: %d rows written, want 0", n)
	}
}

func TestAddFeedingTime_TakesAFullDateAndTime(t *testing.T) {
	for _, ts := range []string{"2026-12-02T08:30", "2026-12-02T08:30:15", "2026-12-02T07:30:00Z", "2026-12-02T08:30:00.123+01:00"} {
		db := feedingTestDB(t)
		if code := postFeeding(t, db, map[string]string{"timestamp": ts}); code != http.StatusOK {
			t.Errorf("timestamp %q: got %d, want 200", ts, code)
		}
		if n := feedingRows(t, db); n != 1 {
			t.Errorf("timestamp %q: %d rows written, want 1", ts, n)
		}
	}
}
