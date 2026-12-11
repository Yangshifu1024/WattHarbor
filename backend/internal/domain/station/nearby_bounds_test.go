package station

import (
	"context"
	"database/sql"
	"testing"

	"go.laravel.com/db"

	"wattharbor/internal/platform/mysql"
)

func TestNearbyBounds(t *testing.T) {
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	if _, err = sqlDB.Exec("CREATE TABLE station (id INTEGER, latitude REAL, longitude REAL)"); err != nil {
		t.Fatal(err)
	}
	conn, err := mysql.WrapLaravelDB(sqlDB, db.SQLite)
	if err != nil {
		t.Fatal(err)
	}
	ctx := mysql.AttachContext(context.Background(), conn)
	for _, tc := range []struct {
		name                           string
		lon, lat, targetLon, targetLat float64
		want                           bool
	}{
		{"本地", 121, 31, 121.01, 31, true}, {"远方", 121, 31, 122, 31, false},
		{"日期线向东", 179.99, 0, -179.99, 0, true}, {"日期线向西", -179.99, 0, 179.99, 0, true},
		{"北极", 120, 89.99, -60, 89.99, true}, {"南极", 120, -89.99, -60, -89.99, true},
		{"半米舍入", 0, 0, 0, 0.044968, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := sqlDB.Exec("DELETE FROM station"); err != nil {
				t.Fatal(err)
			}
			if _, err := sqlDB.Exec("INSERT INTO station VALUES(1,?,?)", tc.targetLat, tc.targetLon); err != nil {
				t.Fatal(err)
			}
			count, err := withinSearchBounds(db.Table("station"), tc.lon, tc.lat, 5).Count(ctx)
			if err != nil || (count == 1) != tc.want {
				t.Fatalf("count=%d, err=%v", count, err)
			}
		})
	}
}
