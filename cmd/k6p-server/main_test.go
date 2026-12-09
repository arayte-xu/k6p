package main

import "testing"

func TestParseAgents(t *testing.T) {
	cases := []struct {
		in   string
		want string // id|url 串起来，便于一眼比对
	}{
		{"http://a:19090", "a:19090|http://a:19090"},
		{"http://a:19090,http://b:19091", "a:19090|http://a:19090 b:19091|http://b:19091"},
		// 指定 id：容量是按 -id 存在库里的，能用 id 才对得上。
		{"web-01=http://a:19090", "web-01|http://a:19090"},
		{"web-01 = http://a:19090 , web-02=http://b:19091", "web-01|http://a:19090 web-02|http://b:19091"},
		{"  ", ""},
	}
	for _, c := range cases {
		got := ""
		for i, a := range parseAgents(c.in) {
			if i > 0 {
				got += " "
			}
			got += a.ID + "|" + a.URL
		}
		if got != c.want {
			t.Errorf("parseAgents(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestParseAgentsKeepsURLWithEquals url 里带查询参数时不能把 = 当分隔符。
func TestParseAgentsKeepsURLWithEquals(t *testing.T) {
	list := parseAgents("http://a:19090/path?x=1")
	if len(list) != 1 || list[0].URL != "http://a:19090/path?x=1" {
		t.Fatalf("parseAgents = %+v", list)
	}
	if list[0].ID != "a:19090" {
		t.Fatalf("id 应取 host，得到 %q", list[0].ID)
	}
}
