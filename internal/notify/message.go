package notify

import (
	"strings"
	"unicode/utf8"
)

// maxDetailRunes bounds the technical detail quoted in a message.
const maxDetailRunes = 400

var severityLabel = map[string]string{Info: "اطلاع", Warn: "هشدار", Crit: "بحرانی"}

// Format renders ev as a short Persian message naming the mirror/volume.
func Format(ev Event) Message {
	name := oneLine(ev.Name)
	if name == "" {
		name = oneLine(ev.Subject)
	}
	var title, text string
	switch ev.Kind {
	case RunFailed:
		title = "همگام‌سازی ناموفق: " + name
		text = "همگام‌سازی میرور «" + name + "» ناموفق بود."
	case MirrorStale:
		if ev.State == "broken" {
			title = "میرور خراب: " + name
			text = "میرور «" + name + "» خراب است (دیسک یا مسیر مقصد در دسترس نیست)."
		} else {
			title = "میرور کهنه: " + name
			text = "میرور «" + name + "» از مخزن اصلی عقب مانده و کهنه است."
		}
	case MirrorRecovered:
		title = "میرور سالم شد: " + name
		text = "میرور «" + name + "» دوباره سالم و به‌روز است."
	case VolumeLow:
		title = "فضای دیسک کم: " + name
		text = "فضای آزاد دیسک «" + name + "» رو به پایان است."
	case VolumeUnmounted:
		title = "دیسک در دسترس نیست: " + name
		text = "دیسک «" + name + "» mount نیست یا شناسه‌ی آن درست نیست."
	case FetcherDown:
		title = "میرور لحظه‌ای از کار افتاده"
		text = "سرویس دریافت میرور لحظه‌ای (fetcher) پاسخ نمی‌دهد."
	case VolumeRecovered:
		title = "دیسک سالم شد: " + name
		text = "دیسک «" + name + "» دوباره mount و فضای آن کافی است."
	case FetcherRecovered:
		title = "میرور لحظه‌ای دوباره کار می‌کند"
		text = "سرویس دریافت میرور لحظه‌ای (fetcher) دوباره پاسخ می‌دهد."
	default:
		title, text = ev.Kind+": "+name, ev.Kind+": "+name
	}
	label := severityLabel[ev.Severity]
	body := "mirrord · " + label + "\n" + text
	if d := clip(strings.TrimSpace(ev.Detail), maxDetailRunes); d != "" {
		body += "\n" + d
	}
	return Message{Title: "[mirrord] " + title, Body: body}
}

// oneLine removes control characters (header safety for e-mail subjects).
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
}

func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n]) + "…"
}
