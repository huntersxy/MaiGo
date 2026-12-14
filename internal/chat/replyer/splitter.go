package replyer

import (
	"math/rand/v2"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	splitterNewlineCollapse = regexp.MustCompile(`\n\s*\n+`)
	splitterNewlineBefore   = regexp.MustCompile(`\n\s*([，,。;\s])`)
	splitterNewlineAfter    = regexp.MustCompile(`([，,。;\s])\s*\n`)
	splitterInnerNewlines   = regexp.MustCompile(`[^\S\r\n]*[\r\n]+[^\S\r\n]*`)
)

// sentencePiece 句子内容与尾随分隔符，对齐 Python (content, sep) 元组
type sentencePiece struct {
	content   string
	separator string
}

// SplitIntoSentenceSegments 按标点和短语长度断句。
func SplitIntoSentenceSegments(text string, _ *rand.Rand) []sentencePiece {
	text = splitterNewlineCollapse.ReplaceAllString(text, "\n")
	text = splitterNewlineBefore.ReplaceAllString(text, "\n$1")
	text = splitterNewlineAfter.ReplaceAllString(text, "$1\n")
	runes := []rune(text)
	quoted := buildInsideQuoteFlags(text)
	pieces := make([]sentencePiece, 0, 8)
	start := 0
	flush := func(end int, sep string) {
		content := strings.TrimSpace(string(runes[start:end]))
		if content != "" {
			content = splitterInnerNewlines.ReplaceAllString(content, " ")
			pieces = append(pieces, sentencePiece{content: content, separator: sep})
		} else if len(pieces) > 0 && sep != "" && sep != " " {
			last := &pieces[len(pieces)-1]
			if isComma(last.separator) || sep == "\n" {
				last.separator = sep
			}
		}
		start = end + 1
	}
	for i, ch := range runes {
		if quoted[i] || !strings.ContainsRune("，, 。;；\n", ch) {
			continue
		}
		if ch != '\n' {
			if i > 0 && strings.ContainsRune(":：", runes[i-1]) || i+1 < len(runes) && strings.ContainsRune(":：", runes[i+1]) {
				continue
			}
			if ch == ' ' && !canSplitAtSpace(runes[start:i], runes[i+1:]) {
				continue
			}
		}
		flush(i, string(ch))
	}
	flush(len(runes), "")
	if len(pieces) == 0 && strings.TrimSpace(text) != "" {
		return []sentencePiece{{content: text}}
	}
	return mergeShortClauses(pieces)
}

// 空格两侧都有足够长的连续中文时才允许断开。
func canSplitAtSpace(left, right []rune) bool {
	const minLength = 6
	if len(left) < minLength || len(right) < minLength {
		return false
	}
	for i := 0; i < minLength; i++ {
		if !unicode.Is(unicode.Han, left[len(left)-1-i]) || !unicode.Is(unicode.Han, right[i]) {
			return false
		}
	}
	return true
}

func isComma(sep string) bool {
	return sep == "，" || sep == ","
}

func shortLead(s string) bool {
	n := runeLen(s)
	return n <= 3 || (n <= 8 && strings.ContainsFunc(s, isEnglishLetter) &&
		strings.ContainsFunc(s, func(r rune) bool { return unicode.Is(unicode.Han, r) }))
}

// 短引子优先接下文，末尾短句接回上文。仅跨逗号合并。
func mergeShortClauses(pieces []sentencePiece) []sentencePiece {
	out := pieces[:0]
	for i := 0; i < len(pieces); i++ {
		cur := pieces[i]
		for isComma(cur.separator) && i+1 < len(pieces) {
			next := pieces[i+1]
			shortTail := !isComma(next.separator) && runeLen(next.content) <= 3
			if !shortLead(cur.content) && !shortTail {
				break
			}
			cur.content += cur.separator + next.content
			cur.separator = next.separator
			i++
		}
		out = append(out, cur)
	}
	return out
}

func buildInsideQuoteFlags(text string) []bool {
	pairs := map[rune]rune{'"': '"', '\'': '\'', '“': '”', '‘': '’', '「': '」', '『': '』'}
	runes := []rune(text)
	flags := make([]bool, len(runes))
	var closing rune
	for i, ch := range runes {
		if ch == '\'' && i > 0 && i+1 < len(runes) && isEnglishLetter(runes[i-1]) && isEnglishLetter(runes[i+1]) {
			continue
		}
		if closing == 0 {
			closing = pairs[ch]
		} else if ch == closing {
			closing = 0
		} else {
			flags[i] = true
		}
	}
	return flags
}

func isEnglishLetter(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

// NormalizeTypoSentence 去掉段尾逗号分隔符逻辑，供 LLM 断句路径使用
func NormalizeTypoSentence(sentence string) (content, separator string) {
	content = strings.TrimRight(sentence, "，, \t\r\n")
	if content == "" {
		return sentence, ""
	}
	sepRunes := []rune(sentence[len(content):])
	separator = string(sepRunes)
	if strings.ContainsAny(separator, "，,") && strings.TrimSpace(content) != "" {
		return content, separator
	}
	return sentence, ""
}

func runeLen(s string) int {
	return utf8.RuneCountInString(s)
}
