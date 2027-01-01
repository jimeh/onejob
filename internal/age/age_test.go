package age

import (
	"testing"
	"time"
)

func TestText(t *testing.T) {
	for d, want := range map[time.Duration]string{
		-time.Hour:                       "0s",
		0:                                "0s",
		time.Minute - 1:                  "59s",
		time.Minute:                      "1m",
		time.Hour - 1:                    "59m",
		time.Hour:                        "1h",
		3*time.Hour + 12*time.Minute + 5: "3h12m",
		24*time.Hour - 1:                 "23h59m",
		48*time.Hour + 59*time.Minute:    "2d",
		52 * time.Hour:                   "2d4h",
	} {
		if got := Text(d); got != want {
			t.Errorf("Text(%v) = %q, want %q", d, got, want)
		}
	}
}
