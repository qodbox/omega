package scheduler

import (
	"testing"
	"time"
	_ "time/tzdata" // the zone database, whatever the machine running the tests has
)

func TestADailyTaskKeepsItsWallClockTimeAcrossDaylightSaving(t *testing.T) {
	paris, err := time.LoadLocation("Europe/Paris")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		from time.Time
		want time.Time
	}{
		{
			name: "the night clocks go forward",
			from: time.Date(2026, 3, 28, 3, 30, 0, 0, paris),
			want: time.Date(2026, 3, 29, 3, 0, 0, 0, paris),
		},
		{
			name: "the night clocks go back",
			from: time.Date(2026, 10, 24, 3, 30, 0, 0, paris),
			want: time.Date(2026, 10, 25, 3, 0, 0, 0, paris),
		},
		{
			name: "later the same day",
			from: time.Date(2026, 6, 1, 1, 0, 0, 0, paris),
			want: time.Date(2026, 6, 1, 3, 0, 0, 0, paris),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := nextDaily(tc.from, "03:00")
			if !got.Equal(tc.want) {
				t.Errorf("nextDaily(%s) = %s, want %s", tc.from, got, tc.want)
			}
		})
	}
}
