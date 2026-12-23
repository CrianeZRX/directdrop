package main

import (
	"strings"
	"testing"
)

func TestNewerVersion(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"v1.0.1", "1.0.0", true}, {"1.10.0", "1.9.9", true}, {"2.0.0", "1.99.99", true},
		{"1.0.0", "1.0.0", false}, {"1.0.0", "1.0.1", false}, {"v1.0", "0.9.0", false},
		{"1.0.1-beta", "1.0.0", false}, {"../../x", "1.0.0", false},
	} {
		if got := newerVersion(c.a, c.b); got != c.want {
			t.Errorf("newerVersion(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

func TestParseRelease(t *testing.T) {
	u := &updater{prefix: "https://github.com/" + updateRepo + "/releases/download/"}
	digest := strings.Repeat("ab", 32)
	body := func(url string) string {
		return `{"tag_name":"v1.2.3","assets":[{"name":"notes.txt","browser_download_url":"x","size":1},
			{"name":"DirectDrop-1.2.3.zip","size":10,"digest":"sha256:` + digest + `","browser_download_url":"` + url + `"}]}`
	}
	good := u.prefix + "v1.2.3/DirectDrop-1.2.3.zip"
	r, err := u.parseRelease(strings.NewReader(body(good)))
	if err != nil || r.version != "1.2.3" || r.asset != good || r.sha256 != digest {
		t.Fatalf("%+v %v", r, err)
	}
	// 安装包不在自己的仓库里：不能用。
	if r, _ := u.parseRelease(strings.NewReader(body("https://example.com/DirectDrop-1.2.3.zip"))); r.asset != "" {
		t.Fatalf("接受了别处的安装包: %+v", r)
	}
	if _, err := u.parseRelease(strings.NewReader(`{"tag_name":"nightly"}`)); err == nil {
		t.Fatal("接受了看不懂的版本号")
	}
}

func TestParseProxy(t *testing.T) {
	const on = "<dictionary> {\n  HTTPSEnable : 1\n  HTTPSPort : 7890\n  HTTPSProxy : 127.0.0.1\n  SOCKSEnable : 1\n  SOCKSPort : 7891\n  SOCKSProxy : 127.0.0.1\n}"
	for in, want := range map[string]string{
		on: "http://127.0.0.1:7890",
		strings.Replace(on, "HTTPSEnable : 1", "HTTPSEnable : 0", 1): "socks5://127.0.0.1:7891",
		"<dictionary> {\n  HTTPSEnable : 0\n}":                       "",
	} {
		got := ""
		if p := parseProxy(in); p != nil {
			got = p.String()
		}
		if got != want {
			t.Errorf("得到 %q，应为 %q", got, want)
		}
	}
}
