package main

import "testing"

func TestParseAccounts(t *testing.T) {
	acc := func(id, enabled string) string {
		return `<dict><key>AccountDSID</key><integer>123</integer><key>AccountID</key><string>` + id + `</string>
			<key>LoggedIn</key><true/><key>Services</key><array>
			<dict><key>Name</key><string>MAIL</string><key>Enabled</key><true/></dict>
			<dict><key>Name</key><string>MOBILE_DOCUMENTS</string><key>Enabled</key><` + enabled + `/></dict></array></dict>`
	}
	doc := func(accounts string) string {
		return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>Accounts</key><array>` + accounts + `</array></dict></plist>`
	}
	for _, c := range []struct{ in, want string }{
		{doc(acc("yu@icloud.com", "true")), "yu@icloud.com"},
		{doc(acc("mail-only@icloud.com", "false") + acc("a&amp;b@icloud.com", "true")), "a&b@icloud.com"},
		{doc(acc("yu@icloud.com", "false")), "yu@icloud.com"},
		{doc(""), ""}, {`<plist version="1.0"><dict/></plist>`, ""}, {"", ""}, {"<plist><dict><key>", ""},
	} {
		if got := parseAccounts(c.in); got != c.want {
			t.Errorf("得到 %q，应为 %q", got, c.want)
		}
	}
}
