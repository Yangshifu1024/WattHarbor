package station

import "testing"

func TestNearbyRejectsNonFiniteValues(t *testing.T) {
	for _, raw := range []string{"latitude=NaN&longitude=0", "latitude=0&longitude=NaN", "latitude=0&longitude=Inf"} {
		if _, err := ParseCoordinates(raw); err == nil {
			t.Errorf("接受无效坐标 %s", raw)
		}
	}
	for _, raw := range []string{"radius_km=NaN", "radius_km=Inf"} {
		if _, err := ParseRadiusKM(raw); err == nil {
			t.Errorf("接受无效半径 %s", raw)
		}
	}
	for _, raw := range []string{"radius_km=1", "radius_km=50", ""} {
		if _, err := ParseRadiusKM(raw); err != nil {
			t.Fatal(err)
		}
	}
}
