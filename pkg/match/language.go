package match

import (
	"strings"
	"unicode"
)

// functionWords are short words that say which language a title is in, each
// naming one language: only words no other language listed here writes alike
// ("die", "de", "la", "del", "das" and "le" are left out).
var functionWords = map[string]string{
	"the": "en", "of": "en", "and": "en", "with": "en", "from": "en",
	"der": "de", "und": "de", "dem": "de", "ein": "de", "eine": "de", "vom": "de", "zum": "de", "zur": "de",
	"les": "fr", "du": "fr", "et": "fr", "aux": "fr",
	"el": "es", "los": "es", "las": "es", "y": "es",
	"il": "it", "gli": "it", "della": "it", "delle": "it", "degli": "it",
	"het": "nl", "een": "nl",
}

// TitleLanguage is the language a title's own words clearly say it is in, as an
// ISO 639-1 code: two or more function words of one language and none of
// another ("The Sign of the Four" is "en"). "" when they say less: one word ("Der
// Avalon-Ritus", "Die Another Day"), none, or two languages. Narrow on purpose:
// it is evidence only against a candidate whose title shares nothing with the
// book's (server#608), never the book's language.
func TitleLanguage(title string) string {
	lang, n := "", 0
	for _, w := range strings.FieldsFunc(strings.ToLower(title), func(r rune) bool { return !unicode.IsLetter(r) }) {
		l, ok := functionWords[w]
		switch {
		case !ok:
		case lang == "" || l == lang:
			lang, n = l, n+1
		default:
			return ""
		}
	}
	if n < 2 {
		return ""
	}
	return lang
}
