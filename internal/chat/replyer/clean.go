package replyer

import (
	"fmt"
	"math/rand/v2"
	"regexp"
	"strings"
	"unicode"
)

var chineseBracketContentPattern = regexp.MustCompile(`[(\[（][^()\[\]（）\r\n]*[\x{4e00}-\x{9fff}][^()\[\]（）\r\n]*[)\]）]`)

// stripChineseParentheticalContent 移除括号内含中文的动作或旁白内容，保留纯符号、英文与数学括号
func stripChineseParentheticalContent(text string) string {
	if text == "" {
		return text
	}
	cleaned := text
	for {
		next := chineseBracketContentPattern.ReplaceAllString(cleaned, "")
		if next == cleaned {
			return cleaned
		}
		cleaned = next
	}
}

func westernRatio(paragraph string) float64 {
	var alnum []rune
	for _, r := range paragraph {
		if unicode.IsLetter(r) || unicode.IsNumber(r) { // Python str.isalnum()
			alnum = append(alnum, r)
		}
	}
	if len(alnum) == 0 {
		return 0
	}
	western := 0
	for _, r := range alnum {
		if isEnglishLetter(r) {
			western++
		}
	}
	return float64(western) / float64(len(alnum))
}

func randomDefaultReply(nickname string, rng *rand.Rand) string {
	replies := []string{
		nickname + "不知道哦",
		nickname + "不知道",
		"不知道哦",
		"不知道",
		"不晓得",
		"懒得说",
		"()",
	}
	return replies[rng.IntN(len(replies))]
}

// kaomojiEntry 占位符与原文的有序映射；Python dict 保持插入顺序，恢复时按序 replace
type kaomojiEntry struct {
	placeholder string
	text        string
}

// kaomojiMapping 对应 utils.protect_kaomoji 返回的 placeholder_to_kaomoji
type kaomojiMapping []kaomojiEntry

// kaomojiPattern 逐字移植 utils.py 中的正则：
//
//	([(\[（【][^()\[\]（）【】]*?[^一-龥a-zA-Z0-9\s][^()\[\]（）【】]*?[)\]）】])
//	|
//	([▼▽・ᴥω･﹏^><≧≦￣｀´∀ヮДд︿﹀へ｡ﾟ╥╯╰︶︹•⁄]{2,15})
//
// Python 的 \s 为 Unicode 空白，这里显式列出 str.isspace 覆盖的码位
const pyUnicodeWhitespace = `\x{0020}\t\n\v\f\r\x{001C}-\x{001F}\x{0085}\x{00A0}\x{1680}\x{2000}-\x{200A}\x{2028}\x{2029}\x{202F}\x{205F}\x{3000}`

var kaomojiPattern = regexp.MustCompile(
	`([(\[（【][^()\[\]（）【】]*?[^一-龥a-zA-Z0-9()\[\]（）【】` + pyUnicodeWhitespace + `][^()\[\]（）【】]*?[)\]）】])` +
		`|([▼▽・ᴥω･﹏^><≧≦￣｀´∀ヮДд︿﹀へ｡ﾟ╥╯╰︶︹•⁄]{2,15})`,
)

// protectKaomoji 移植 utils.protect_kaomoji
func protectKaomoji(text string, enabled bool) (protected string, mapping kaomojiMapping) {
	if !enabled {
		return text, nil
	}
	matches := kaomojiPattern.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return text, nil
	}
	for _, groups := range matches {
		kaomoji := ""
		if len(groups) > 1 && groups[1] != "" {
			kaomoji = groups[1]
		} else if len(groups) > 2 {
			kaomoji = groups[2]
		}
		if kaomoji == "" {
			continue
		}
		// 已标记的表情包引用不参与保护
		if strings.HasPrefix(kaomoji, "[表情包") && strings.HasSuffix(kaomoji, "]") {
			continue
		}
		placeholder := fmt.Sprintf("__KAOMOJI_%d__", len(mapping))
		text = strings.Replace(text, kaomoji, placeholder, 1)
		mapping = append(mapping, kaomojiEntry{placeholder: placeholder, text: kaomoji})
	}
	return text, mapping
}

// recoverKaomoji 移植 utils.recover_kaomoji；逐占位符全量替换
func recoverKaomoji(texts []string, mapping kaomojiMapping, enabled bool) []string {
	if !enabled || len(mapping) == 0 {
		return texts
	}
	out := make([]string, len(texts))
	for i, sentence := range texts {
		for _, entry := range mapping {
			sentence = strings.ReplaceAll(sentence, entry.placeholder, entry.text)
		}
		out[i] = sentence
	}
	return out
}
