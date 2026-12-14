package web

import (
	"fmt"
	"html"
	"math"
	"net/http"
	"strconv"
	"strings"

	"vitals/internal/engine"
)

// badge renders an SVG badge with a chart value or an alert status, for
// embedding in READMEs, wikis or other dashboards.
func (s *Server) badge(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	h := s.E.Host(q.Get("host"))
	label, value, color := q.Get("label"), "-", "#8b8d98"
	if h != nil {
		if alert := q.Get("alarm"); alert != "" {
			for _, a := range s.Health.Instances(h.GUID(), false) {
				if a.Name == alert && (q.Get("chart") == "" || a.Chart == q.Get("chart")) {
					if label == "" {
						label = a.Name
					}
					value = a.Status
					if a.Value != nil {
						value = strings.ToLower(a.Status) + " " + fmtNum(*a.Value, 1) + unitSuffix(a.Units)
					}
					color = map[string]string{"CRITICAL": "#e5484d", "WARNING": "#f5a524", "CLEAR": "#30a46c"}[a.Status]
					if color == "" {
						color = "#8b8d98"
					}
					break
				}
			}
		} else if c := h.Chart(q.Get("chart")); c != nil {
			after := qint(r, "after", -60)
			var dims []string
			if d := q.Get("dimensions"); d != "" {
				dims = strings.Split(d, "|")
			}
			res := c.Data(engine.DataRequest{After: after, Points: 1, Group: q.Get("group"), Tier: -1, Dims: dims})
			sum, n := 0.0, 0
			for _, se := range res.Series {
				for _, v := range se.Values {
					if !math.IsNaN(v) {
						sum += v
						n++
					}
				}
			}
			prec := int(qint(r, "precision", 1))
			if label == "" {
				label = c.Def().Title
			}
			units := q.Get("units")
			if units == "" {
				units = c.Def().Units
			}
			if n > 0 {
				v := sum
				if q.Get("multiply") != "" {
					m, _ := strconv.ParseFloat(q.Get("multiply"), 64)
					v *= m
				}
				if q.Get("divide") != "" {
					d, _ := strconv.ParseFloat(q.Get("divide"), 64)
					if d != 0 {
						v /= d
					}
				}
				value = fmtNum(v, prec) + unitSuffix(units)
				color = "#30a46c"
				if wv := q.Get("warning"); wv != "" {
					if t, err := strconv.ParseFloat(wv, 64); err == nil && v >= t {
						color = "#f5a524"
					}
				}
				if cv := q.Get("critical"); cv != "" {
					if t, err := strconv.ParseFloat(cv, 64); err == nil && v >= t {
						color = "#e5484d"
					}
				}
			}
		}
	}
	if c := q.Get("value_color"); c != "" && !strings.ContainsAny(c, `"<>&`) {
		color = c
	}
	if label == "" {
		label = "vitals"
	}
	lw, vw := textWidth(label)+12, textWidth(value)+12
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "no-cache")
	fmt.Fprintf(w, `<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="20" role="img" aria-label="%s: %s">`+
		`<rect rx="3" width="%d" height="20" fill="#555"/><rect rx="3" x="%d" width="%d" height="20" fill="%s"/>`+
		`<rect x="%d" width="4" height="20" fill="%s"/>`+
		`<g fill="#fff" text-anchor="middle" font-family="Verdana,DejaVu Sans,sans-serif" font-size="11">`+
		`<text x="%d" y="14">%s</text><text x="%d" y="14">%s</text></g></svg>`,
		lw+vw, html.EscapeString(label), html.EscapeString(value), lw+vw, lw, vw, color, lw, color, lw/2, html.EscapeString(label), lw+vw/2, html.EscapeString(value))
}

func textWidth(s string) int { return int(float64(len([]rune(s))) * 6.6) }

func fmtNum(v float64, prec int) string {
	if prec < 0 {
		prec = 0
	}
	return strconv.FormatFloat(v, 'f', prec, 64)
}

func unitSuffix(u string) string {
	switch u {
	case "percentage", "%":
		return "%"
	case "":
		return ""
	}
	return " " + u
}
