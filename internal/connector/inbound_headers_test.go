package connector

import (
	"net/http"
	"reflect"
	"testing"
)

func TestAFlowSeesTheRequestHeadersLowerCased(t *testing.T) {
	h := http.Header{}
	h.Add("User-Agent", "curl/8")
	h.Add("CF-IPCountry", "AR")
	h.Add("X-Multi", "first")
	h.Add("X-Multi", "second")

	got := InboundHeaders(h, nil)
	want := map[string]interface{}{"user-agent": "curl/8", "cf-ipcountry": "AR", "x-multi": "first"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("headers = %v, want %v", got, want)
	}
}

func TestExposeHeadersKeepsOnlyWhatItNames(t *testing.T) {
	h := http.Header{}
	h.Add("Authorization", "Bearer secret")
	h.Add("Cookie", "session=1")
	h.Add("CF-IPCountry", "AR")

	got := InboundHeaders(h, []string{"cf-ipcountry", "User-Agent"})
	if !reflect.DeepEqual(got, map[string]interface{}{"cf-ipcountry": "AR"}) {
		t.Fatalf("headers = %v", got)
	}
	if got := InboundHeaders(h, []string{}); len(got) != 0 {
		t.Fatalf("an empty expose_headers exposed %v", got)
	}
}

func TestExposeHeadersIsReadFromTheConfiguration(t *testing.T) {
	names, err := ExposeHeaders(nil)
	if err != nil || names != nil {
		t.Fatalf("absent = %v, %v; want nil (every header)", names, err)
	}
	names, err = ExposeHeaders([]interface{}{"user-agent", "cf-ipcountry"})
	if err != nil || !reflect.DeepEqual(names, []string{"user-agent", "cf-ipcountry"}) {
		t.Fatalf("names = %v, %v", names, err)
	}
	names, err = ExposeHeaders([]interface{}{})
	if err != nil || names == nil || len(names) != 0 {
		t.Fatalf("empty = %#v, %v; want an empty, non-nil list (no header)", names, err)
	}
	for _, bad := range []interface{}{"user-agent", []interface{}{1}, []interface{}{" "}} {
		if _, err := ExposeHeaders(bad); err == nil {
			t.Errorf("%#v accepted", bad)
		}
	}
}
