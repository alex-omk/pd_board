package theme

import (
	"net/http/httptest"
	"testing"
)

func TestFromRequest(t *testing.T) {
	for value, want := range map[string]string{"light": "light", "dark": "dark", "auto": "", "": "", "blue": ""} {
		r := httptest.NewRequest("GET", "/", nil)
		if value != "" {
			r.Header.Set("Cookie", Cookie+"="+value)
		}
		if got := FromRequest(r); got != want {
			t.Errorf("cookie %q: got %q, want %q", value, got, want)
		}
	}
}
