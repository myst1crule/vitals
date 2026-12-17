package pattern

import "testing"

func TestMatch(t *testing.T) {
	for _, c := range []struct {
		p, s string
		want bool
	}{
		{"*", "a/b", true},
		{"/dev/*", "/dev/shm/x", true},
		{"!/dev !/dev/* *", "/dev/shm", false},
		{"!/dev !/dev/* *", "/home", true},
		{"!*", "x", false},
		{"a*c*e", "abcde", true},
		{"a*a", "a", false},
		{"*_TEMP", "CPU_TEMP", true},
		{"wl*", "eth0", false},
		{"", "x", false},
	} {
		if got := Match(c.p, c.s); got != c.want {
			t.Errorf("Match(%q, %q) = %v", c.p, c.s, got)
		}
	}
}

func TestLabels(t *testing.T) {
	ls := ParseLabels("device=!wl* * mount_point=/data*")
	if len(ls) != 2 || ls[0].Pattern != "!wl* *" || ls.String() != "device=!wl* * mount_point=/data*" {
		t.Fatalf("%+v %q", ls, ls.String())
	}
	if !ls.Match(map[string]string{"device": "eth0", "mount_point": "/data/x"}) ||
		ls.Match(map[string]string{"device": "wlan0", "mount_point": "/data"}) ||
		ls.Match(map[string]string{"device": "eth0"}) {
		t.Fatal("label matching")
	}
}
