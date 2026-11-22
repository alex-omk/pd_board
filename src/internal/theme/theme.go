// Package theme reads the Auto | Light | Dark choice that the switch in the
// page header stores in a cookie, so pages are rendered in that theme from
// the first paint.
package theme

import "net/http"

// Cookie is set by /static/theme.js: "auto", "light" or "dark".
const Cookie = "pdboard_theme"

// FromRequest returns "light" or "dark" if the user picked one, or "" for
// Auto (follow the system setting).
func FromRequest(r *http.Request) string {
	if c, err := r.Cookie(Cookie); err == nil && (c.Value == "light" || c.Value == "dark") {
		return c.Value
	}
	return ""
}
