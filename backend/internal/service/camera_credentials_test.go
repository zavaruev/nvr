package service

import "testing"

func TestMaskRTSPURL(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "standard userinfo password",
			in:   "rtsp://user:secret@cam-gw.example.com:11554/live/main",
			want: "rtsp://user:*****@cam-gw.example.com:11554/live/main",
		},
		{
			name: "percent-encoded userinfo password",
			in:   "rtsp://user:secret%21@cam-gw.example.com:12554/stream=0",
			want: "rtsp://user:*****@cam-gw.example.com:12554/stream=0",
		},
		{
			name: "rtsps scheme with special chars in password",
			in:   "rtsps://admin:P@ss:w0rd@192.168.1.10:322/h264",
			want: "rtsps://admin:*****@192.168.1.10:322/h264",
		},
		{
			name: "path parameter password",
			in:   "rtsp://cam-gw.example.com:13554/user=admin&password=secret!&channel=1&stream=0.sdp?",
			want: "rtsp://cam-gw.example.com:13554/user=admin&password=*****&channel=1&stream=0.sdp?",
		},
		{
			name: "query parameter passwd and pwd case insensitive",
			in:   "rtsp://192.168.1.20:554/stream?user=admin&PASSWD=abc123&pwd=xyz",
			want: "rtsp://192.168.1.20:554/stream?user=admin&PASSWD=*****&pwd=*****",
		},
		{
			name: "no password in url",
			in:   "rtsp://192.168.1.10:554/stream=0",
			want: "rtsp://192.168.1.10:554/stream=0",
		},
		{
			name: "username only without password",
			in:   "rtsp://admin@192.168.1.10/stream=0",
			want: "rtsp://admin@192.168.1.10/stream=0",
		},
		{
			name: "empty url",
			in:   "",
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := MaskRTSPURL(tc.in); got != tc.want {
				t.Fatalf("MaskRTSPURL(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestRestoreMaskedRTSPPassword(t *testing.T) {
	tests := []struct {
		name     string
		newURL   string
		oldURL   string
		fallback string
		want     string
	}{
		{
			name:   "preserves userinfo password when port changes",
			newURL: "rtsp://user:*****@cam-gw.example.com:11555/live/sub",
			oldURL: "rtsp://user:secret%21@cam-gw.example.com:11554/live/main",
			want:   "rtsp://user:secret%21@cam-gw.example.com:11555/live/sub",
		},
		{
			name:   "preserves parameter password when stream changes",
			newURL: "rtsp://cam-gw.example.com:13554/user=admin&password=*****&channel=1&stream=1.sdp?",
			oldURL: "rtsp://cam-gw.example.com:13554/user=admin&password=secret!&channel=1&stream=0.sdp?",
			want:   "rtsp://cam-gw.example.com:13554/user=admin&password=secret!&channel=1&stream=1.sdp?",
		},
		{
			name:     "uses fallback password when oldURL had no embedded password",
			newURL:   "rtsp://user:*****@192.168.1.10:554/stream=0",
			oldURL:   "rtsp://192.168.1.10:554/stream=0",
			fallback: "fromSettings99",
			want:     "rtsp://user:fromSettings99@192.168.1.10:554/stream=0",
		},
		{
			name:     "replaces mask with new password when operator typed new one",
			newURL:   "rtsp://user:newSecret@cam-gw.example.com:11554/live/main",
			oldURL:   "rtsp://user:oldSecret@cam-gw.example.com:11554/live/main",
			fallback: "oldSecret",
			want:     "rtsp://user:newSecret@cam-gw.example.com:11554/live/main",
		},
		{
			name:     "does not restore literal mask from fallback",
			newURL:   "rtsp://user:*****@192.168.1.10/stream=0",
			oldURL:   "rtsp://user:*****@192.168.1.10/stream=0",
			fallback: RTSPPasswordMask,
			want:     "rtsp://user:*****@192.168.1.10/stream=0",
		},
		{
			name:     "trims whitespace around masked url",
			newURL:   "  rtsp://user:*****@192.168.1.10:554/stream=0  ",
			oldURL:   "rtsp://user:Secret99@192.168.1.10:554/stream=0",
			fallback: "",
			want:     "rtsp://user:Secret99@192.168.1.10:554/stream=0",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := RestoreMaskedRTSPPassword(tc.newURL, tc.oldURL, tc.fallback); got != tc.want {
				t.Fatalf("RestoreMaskedRTSPPassword(%q) = %q, want %q", tc.newURL, got, tc.want)
			}
		})
	}
}

func TestReplaceRTSPPassword(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		pass string
		want string
	}{
		{
			name: "replaces userinfo cleartext password",
			raw:  "rtsp://imp:OldPass@203.0.113.29:42554/stream=0",
			pass: "NewPass!@#",
			want: "rtsp://imp:NewPass!@#@203.0.113.29:42554/stream=0",
		},
		{
			name: "replaces masked userinfo password",
			raw:  "rtsp://imp:*****@203.0.113.29:42554/stream=0",
			pass: "NewPass",
			want: "rtsp://imp:NewPass@203.0.113.29:42554/stream=0",
		},
		{
			name: "replaces parameter password including dollar signs literally",
			raw:  "rtsp://cam.example.com:13554/user=admin&password=OldPass&channel=1&stream=0.sdp?",
			pass: "New$1Pass",
			want: "rtsp://cam.example.com:13554/user=admin&password=New$1Pass&channel=1&stream=0.sdp?",
		},
		{
			name: "keeps url without embedded password untouched",
			raw:  "rtsp://192.168.1.10:554/stream=0",
			pass: "NewPass",
			want: "rtsp://192.168.1.10:554/stream=0",
		},
		{
			name: "ignores mask or empty new password",
			raw:  "rtsp://imp:OldPass@203.0.113.29:42554/stream=0",
			pass: RTSPPasswordMask,
			want: "rtsp://imp:OldPass@203.0.113.29:42554/stream=0",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ReplaceRTSPPassword(tc.raw, tc.pass); got != tc.want {
				t.Fatalf("ReplaceRTSPPassword(%q, %q) = %q, want %q", tc.raw, tc.pass, got, tc.want)
			}
		})
	}
}

func TestSameRTSPHostPort(t *testing.T) {
	tests := []struct {
		name string
		a, b string
		want bool
	}{
		{
			name: "same host and explicit port with different path and mask",
			a:    "rtsp://imp:*****@203.0.113.29:42554/stream=2",
			b:    "rtsp://imp:Secret%21@203.0.113.29:42554/stream=0",
			want: true,
		},
		{
			name: "explicit 554 matches omitted default port",
			a:    "rtsp://user:*****@Cam.Example.COM/live/main",
			b:    "rtsp://user:pass@cam.example.com:554/live/sub",
			want: true,
		},
		{
			name: "different forwarded ports on same host do not match",
			a:    "rtsp://user:*****@cam.example.com:11554/live/main",
			b:    "rtsp://user:pass@cam.example.com:12554/stream=0",
			want: false,
		},
		{
			name: "ipv6 default and explicit port",
			a:    "rtsp://user:*****@[::1]:554/stream=0",
			b:    "rtsp://user:pass@[::1]/stream=1",
			want: true,
		},
		{
			name: "invalid scheme returns false",
			a:    "http://192.168.1.10/stream",
			b:    "rtsp://192.168.1.10/stream",
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := SameRTSPHostPort(tc.a, tc.b); got != tc.want {
				t.Fatalf("SameRTSPHostPort(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
			}
		})
	}
}

func TestResolveUpdatedStreamURL(t *testing.T) {
	strPtr := func(s string) *string { return &s }

	tests := []struct {
		name    string
		reqURL  *string
		current string
		oldPass string
		newPass string
		want    string
	}{
		{
			name:    "masked url without new password preserves old password",
			reqURL:  strPtr("rtsp://imp:*****@203.0.113.29:42555/stream=0"),
			current: "rtsp://imp:OldPass@203.0.113.29:42554/stream=0",
			oldPass: "OldPass",
			newPass: "",
			want:    "rtsp://imp:OldPass@203.0.113.29:42555/stream=0",
		},
		{
			name:    "masked url with new password prefers new password",
			reqURL:  strPtr("rtsp://imp:*****@203.0.113.29:42555/stream=0"),
			current: "rtsp://imp:OldPass@203.0.113.29:42554/stream=0",
			oldPass: "OldPass",
			newPass: "NewPass",
			want:    "rtsp://imp:NewPass@203.0.113.29:42555/stream=0",
		},
		{
			name:    "nil url with new password updates embedded password in current url",
			reqURL:  nil,
			current: "rtsp://imp:OldPass@203.0.113.29:42554/stream=0",
			oldPass: "OldPass",
			newPass: "NewPass",
			want:    "rtsp://imp:NewPass@203.0.113.29:42554/stream=0",
		},
		{
			name:    "nil url without new password keeps current url",
			reqURL:  nil,
			current: "rtsp://imp:OldPass@203.0.113.29:42554/stream=0",
			oldPass: "OldPass",
			newPass: "",
			want:    "rtsp://imp:OldPass@203.0.113.29:42554/stream=0",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveUpdatedStreamURL(tc.reqURL, tc.current, tc.current, tc.oldPass, tc.newPass); got != tc.want {
				t.Fatalf("resolveUpdatedStreamURL() = %q, want %q", got, tc.want)
			}
		})
	}
}
