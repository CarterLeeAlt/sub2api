package redact

import "testing"

func TestMaskEmail(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "empty", in: "", want: ""},
		{name: "whitespace", in: "   ", want: ""},
		{name: "single char local", in: "a@gmail.com", want: "a***@gmail.com"},
		{name: "two char local", in: "ab@gmail.com", want: "a***@gmail.com"},
		{name: "four char local", in: "john@gmail.com", want: "j***n@gmail.com"},
		{name: "long local keeps two on each side", in: "alice.wang@gmail.com", want: "al***ng@gmail.com"},
		{name: "unicode local", in: "张三丰测试@example.com", want: "张三***测试@example.com"},
		{name: "idempotent on long masked email", in: "al***ng@gmail.com", want: "al***ng@gmail.com"},
		{name: "idempotent on short masked email", in: "a***@gmail.com", want: "a***@gmail.com"},
		{name: "unmasked local containing triple asterisk is still masked", in: "secret***name@gmail.com", want: "se***me@gmail.com"},
		{name: "invalid domain not leaked", in: "user@secret-internal-host", want: "u***"},
		{name: "non-email fallback", in: "notanemail", want: "n***"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := MaskEmail(tc.in); got != tc.want {
				t.Fatalf("MaskEmail(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestMaskAccountText(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "plain alias preserved",
			in:   "主力池-美国节点01",
			want: "主力池-美国节点01",
		},
		{
			name: "embedded ascii email with chinese prefix",
			in:   "主力-alice.wang@gmail.com",
			want: "主力-al***ng@gmail.com",
		},
		{
			name: "embedded hyphenated unicode email fully masked",
			in:   "张-三丰@example.com",
			want: "张***丰@example.com",
		},
		{
			name: "embedded unicode email after whitespace",
			in:   "备用 张三丰测试@example.com",
			want: "备用 张三***测试@example.com",
		},
		{
			name: "mobile number masked",
			in:   "备用号 13812345678",
			want: "备用号 138****5678",
		},
		{
			name: "api key and upstream ids masked",
			in:   "relay sk-proj-AbCdEf1234567890 org_9xK2mNpQ8rSt user-123 acct-123",
			want: "relay sk-*** *** *** ***",
		},
		{
			name: "url and ipv4 masked",
			in:   "proxy https://relay.example.com/v1?key=secret 192.168.1.25:8080",
			want: "proxy https://*** ***.***.***.***",
		},
		{
			name: "invalid ipv4 octets left untouched",
			in:   "v999.1.2.3",
			want: "v999.1.2.3",
		},
		{
			name: "long order number not treated as mobile",
			in:   "order-138123456789012",
			want: "order-138123456789012",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := MaskAccountText(tc.in); got != tc.want {
				t.Fatalf("MaskAccountText(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestExtractFirstEmail(t *testing.T) {
	if got := ExtractFirstEmail("主力-alice.wang@gmail.com (备用)"); got != "alice.wang@gmail.com" {
		t.Fatalf("ExtractFirstEmail() = %q", got)
	}
	if got := ExtractFirstEmail("备用 张三丰测试@example.com"); got != "张三丰测试@example.com" {
		t.Fatalf("ExtractFirstEmail(unicode) = %q", got)
	}
	if got := ExtractFirstEmail("无邮箱账号"); got != "" {
		t.Fatalf("ExtractFirstEmail() = %q, want empty", got)
	}
}
