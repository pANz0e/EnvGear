package planner

import (
	"encoding/json"
	"testing"
)

func TestExtractJSONBalanced(t *testing.T) {
	cases := []struct {
		name string
		in   string
		ok   bool
		want string
	}{
		{"plain", `{"a":1}`, true, `{"a":1}`},
		{"fenced", "```json\n{\"a\":1}\n```", true, `{"a":1}`},
		{"prefix text", `这是计划：{"a":1} 完`, true, `{"a":1}`},
		// 关键回归：前面有一段花括号说明，后面才是正式答案。
		{"two objects", `先看结构 {"x": "y"} 然后答案是 {"a":1}`, true, `{"x": "y"}`},
		{"nested", `{"a":{"b":[1,2]}}`, true, `{"a":{"b":[1,2]}}`},
		{"string braces", `{"a":"}{"}`, true, `{"a":"}{"}`},
		{"escaped quote", `{"a":"x\"}{"}`, true, `{"a":"x\"}{"}`},
		{"broken", `{"a": }`, false, ""},
		{"empty", ``, false, ""},
	}
	for _, c := range cases {
		got, err := extractJSON(c.in)
		if c.ok {
			if err != nil {
				t.Errorf("%s: 应当解析成功，实际 %v", c.name, err)
				continue
			}
			if got != c.want {
				t.Errorf("%s: 得到 %s，期望 %s", c.name, got, c.want)
			}
			if !json.Valid([]byte(got)) {
				t.Errorf("%s: 返回的不是合法 JSON: %s", c.name, got)
			}
		} else if err == nil {
			t.Errorf("%s: 应当报错，实际得到 %s", c.name, got)
		}
	}
}
