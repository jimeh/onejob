// Package age writes how long ago something was, for people.
package age

import (
	"fmt"
	"time"
)

// Text returns a duration in its one or two largest units, such as 40s, 6m, 3h12m or
// 2d4h. A negative one is 0s, because two clocks can differ.
func Text(d time.Duration) string {
	const day = 24 * time.Hour
	two := func(large int, unit string, small int, smallUnit string) string {
		if small == 0 {
			return fmt.Sprintf("%d%s", large, unit)
		}
		return fmt.Sprintf("%d%s%d%s", large, unit, small, smallUnit)
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", max(0, d)/time.Second)
	case d < time.Hour:
		return fmt.Sprintf("%dm", d/time.Minute)
	case d < day:
		return two(int(d/time.Hour), "h", int(d%time.Hour/time.Minute), "m")
	}
	return two(int(d/day), "d", int(d%day/time.Hour), "h")
}
