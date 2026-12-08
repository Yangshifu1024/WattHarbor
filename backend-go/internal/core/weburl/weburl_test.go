package weburl

import "testing"

func TestValidHTTPS(t *testing.T) {
	if !ValidHTTPS("https://example.com/path?a=1", 128) {
		t.Fatal("合法 HTTPS URL 应通过")
	}
	for _, bad := range []string{
		"http://example.com",
		"https:///missing-host",
		"https://example.com/has space",
		"javascript:alert(1)",
		"https://example.com/" + string(make([]byte, 200)),
	} {
		if ValidHTTPS(bad, 128) {
			t.Fatalf("非法 URL %q 不应通过", bad)
		}
	}
}
