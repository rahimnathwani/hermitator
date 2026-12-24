package web

import (
	"fmt"
	"strconv"
	"strings"
)

var weekdays = []string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}

// describeCron puts the schedules people ask for into words. Anything
// else keeps its cron line, which is better than a wrong sentence.
func describeCron(spec string) string {
	raw := "cron " + spec
	f := strings.Fields(spec)
	if len(f) != 5 || f[3] != "*" {
		return raw
	}
	minute, hour, day, dow := f[0], f[1], f[2], f[4]
	if n, ok := strings.CutPrefix(minute, "*/"); ok && hour == "*" && day == "*" && dow == "*" {
		// Only a divisor of 60 runs evenly; */45 does not.
		if every, err := strconv.Atoi(n); err == nil && every > 1 && every < 60 && 60%every == 0 {
			return fmt.Sprintf("every %d minutes", every)
		}
		return raw
	}
	m, err := strconv.Atoi(minute)
	if err != nil || m < 0 || m > 59 {
		return raw
	}
	if hour == "*" && day == "*" && dow == "*" {
		return fmt.Sprintf("every hour at :%02d", m)
	}
	h, err := strconv.Atoi(hour)
	if err != nil || h < 0 || h > 23 {
		return raw
	}
	at := fmt.Sprintf(" at %02d:%02d", h, m)
	switch {
	case day == "*" && dow == "*":
		return "every day" + at
	case day == "*" && dow == "1-5":
		return "every weekday" + at
	case day == "*":
		var names []string
		for _, d := range strings.Split(dow, ",") {
			n, err := strconv.Atoi(d)
			if err != nil || n < 0 || n > 7 {
				return raw
			}
			names = append(names, weekdays[n%7])
		}
		return "every " + strings.Join(names, ", ") + at
	case dow == "*":
		n, err := strconv.Atoi(day)
		if err != nil || n < 1 || n > 31 {
			return raw
		}
		return "monthly on the " + ordinal(n) + at
	}
	return raw
}

func ordinal(n int) string {
	suffix := "th"
	if n < 11 || n > 13 {
		switch n % 10 {
		case 1:
			suffix = "st"
		case 2:
			suffix = "nd"
		case 3:
			suffix = "rd"
		}
	}
	return strconv.Itoa(n) + suffix
}
