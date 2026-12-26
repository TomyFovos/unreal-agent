package tui

import (
	"slices"
	"testing"
)

func TestQuestionOptions(t *testing.T) {
	for _, tt := range []struct {
		name, text, body string
		options          []string
	}{
		{"Japanese", "　【要確認】 いつ実施しますか？\n1. 今すぐ\n2. 明日\n3. 保留　",
			"いつ実施しますか？", []string{"今すぐ", "明日", "保留"}},
		{"Markdown", "**どちらにしますか？**\r\n\r\n  1. **今のまま**（推奨）  \r\n\r\n  2. 切り替える\r\n",
			"**どちらにしますか？**", []string{"**今のまま**（推奨）", "切り替える"}},
		{"bold markers", "【要確認】先にどの試験を行いますか\n**1.** A\n**2.** B",
			"先にどの試験を行いますか", []string{"A", "B"}},
		{"parentheses", "開始時刻が重複しています。\nどちらか選んでください。\n(1) 10:00\n(2) 11:00",
			"開始時刻が重複しています。\nどちらか選んでください。", []string{"10:00", "11:00"}},
		{"without prefix", "Which project?\n1) First\n2) Second", "Which project?", []string{"First", "Second"}},
		{"wide", "保存先は？\n（１）ローカル\n（２）クラウド", "保存先は？", []string{"ローカル", "クラウド"}},
		{"comma", "どちら？\n1、赤\n2、青", "どちら？", []string{"赤", "青"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body, options := questionOptions(tt.text)
			if body != tt.body || !slices.Equal(options, tt.options) {
				t.Fatalf("got (%q, %q), want (%q, %q)", body, options, tt.body, tt.options)
			}
		})
	}
}

func TestQuestionOptionsKeepAmbiguousText(t *testing.T) {
	for _, text := range []string{
		"", "  【要確認】 続けますか？　", "【要確認】はい・いいえで回答してください。",
		"【要確認】1. 赤\n2. 青",
		"【要確認】次の手順で実行してください。\n1. 展開\n2. 起動",
		"結果です。\n1. 成功\n2. 未着手",
		"どれ？\n1. 赤", "どれ？\n2. 赤\n3. 青", "どれ？\n1. 赤\n3. 青",
		"どれ？\n1. 赤\n1. 青", "どれ？\n1. 赤\n2. 青\n2. 緑",
		"どれ？\n1. 赤\n2) 青", "どれ？\n1. 赤\n2. ", "どれ？\n1. 赤\n  2. 青",
		"どれ？\n1. 赤\n補足\n2. 青", "どれ？\n1. 赤\n2. 青\n注記",
		"どれ？\n- 赤\n- 青", "どれ？\n- 赤\n1. 青\n2. 緑",
		"どれ？\n1. 赤\n2. 青\n- 緑", "どれ？\n1.2\n2.4",
		"どれ？\n1. 赤？\n2. 青？", "どれ？\nいつ？\n1. 赤\n2. 青",
		"【要確認】対象を選んでください。\n【要確認】時刻は？\n1. 朝\n2. 夜",
		"どれ？\n    1. 赤\n    2. 青", "どれ？\n~~~\n1. A\n2. B",
		"どれ？\n\x60\x60\x60\n1. 赤\n2. 青\n\x60\x60\x60",
	} {
		if body, options := questionOptions(text); body != text || options != nil {
			t.Errorf("%q became (%q, %q)", text, body, options)
		}
	}
}
