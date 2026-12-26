package tui

import (
	"regexp"
	"strconv"
	"strings"
)

// Split a separately titled report only after a numbered decision. A
// paragraph break alone can introduce a condition on the decision.
func questionSection(text string) string {
	offset, numbered := 0, 0
	blank := false
	for row := range strings.SplitAfterSeq(text, "\n") {
		line := strings.TrimSpace(row)
		if blank && numbered >= 2 && reportHeading.MatchString(line) {
			return strings.TrimSpace(text[:offset])
		}
		blank = line == ""
		if !blank {
			if questionNumber.MatchString(line) {
				numbered++
			} else {
				numbered = 0
			}
		}
		offset += len(row)
	}
	return text
}

// The providers write numbered prose, not a structured set of answers.
// Only lift an unambiguous list. Keep its prompt, URL and supporting facts
// in the modal, even when they span multiple paragraphs.
func questionOptions(text string) (body string, options []string) {
	const label = "【要確認】"
	text = questionSection(text)
	s := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text), label))
	if strings.Contains(s, label) || strings.Contains(s, "```") || strings.Contains(s, "~~~") {
		return text, nil
	}
	var style, indent string
	prompt, facts := false, false
	offset, marks := 0, 0
	for raw := range strings.SplitSeq(s, "\n") {
		start := offset
		offset += len(raw) + 1
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		padding := raw[:strings.Index(raw, line)]
		if options == nil && prompt {
			if strings.HasPrefix(line, "https://") || strings.HasPrefix(line, "http://") {
				continue
			}
			if questionBullet.MatchString(line) && !strings.ContainsAny(line, "?？") &&
				(strings.ContainsAny(line, "：:") || facts && padding != "") {
				facts = true
				continue
			}
		}
		if strings.HasPrefix(padding, "    ") || strings.Contains(padding, "\t") || questionBullet.MatchString(line) {
			return text, nil
		}
		m := questionNumber.FindStringSubmatch(line)
		if m == nil {
			marks += strings.Count(line, "?") + strings.Count(line, "？")
			if options != nil || marks > 1 {
				return text, nil
			}
			prompt = questionPrompt.MatchString(line)
			continue
		}
		if options == nil {
			if !prompt {
				return text, nil
			}
			body, style, indent = strings.TrimSpace(s[:start]), m[2]+m[4], padding
		}
		if padding != indent || m[2]+m[4] != style || m[1] != m[5] ||
			(m[2] != "" && style != "()" && style != "（）") {
			return text, nil
		}
		number := strings.Map(func(r rune) rune {
			if r >= '０' && r <= '９' {
				return r - '０' + '0'
			}
			return r
		}, m[3])
		answer := strings.TrimSpace(m[6])
		if number != strconv.Itoa(len(options)+1) || answer == "" || strings.ContainsAny(answer, "?？") ||
			(strings.ContainsAny(style, ".．") && questionDigit.MatchString(m[6])) {
			return text, nil
		}
		options = append(options, answer)
	}
	if len(options) < 2 {
		return text, nil
	}
	// Explanations in the agent's voice belong in the body, never in the
	// user's reply. Keep the complete list visible when using short labels.
	for i, option := range options {
		label, reason, ok := strings.Cut(option, "。")
		if ok && strings.TrimSpace(reason) != "" && strings.TrimSpace(label) != "" {
			body = s
			options[i] = strings.TrimSpace(label)
		}
	}
	return body, options
}

var (
	reportHeading  = regexp.MustCompile(`^(?:#{1,6}\s+)?(?:\*\*)?(?:【(?:報告|進捗|共有|完了|お知らせ)】|別件(?:です|の|[：:　 ]|$)|[^。？?]+の件(?:\*\*)?[：:]?$)`)
	questionBullet = regexp.MustCompile(`^(?:[+*-] |[・•])`)
	questionPrompt = regexp.MustCompile("(?i)(?:[?？]|(?:ですか|ますか|でしょうか|選択肢|(?:選んで|選択して|回答して)(?:ください|下さい)|choose one|select one|options)[。.:：]?)(?:\\*\\*|__)?$")
	questionNumber = regexp.MustCompile("^([*][*]|__)?([(（]?)([0-9０-９]+)([)）.．、])([*][*]|__)?(.*)$")
	questionDigit  = regexp.MustCompile("^[0-9０-９]")
)
