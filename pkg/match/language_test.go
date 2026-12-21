package match

import "testing"

// TestTitleLanguage: a title's language is said only by two or more function
// words of one language and none of another (server#608).
func TestTitleLanguage(t *testing.T) {
	t.Parallel()
	for title, want := range map[string]string{
		"The Sign of the Four":                     "en",
		"Harry Potter and the Philosopher's Stone": "en",
		"Harry Potter und der Stein der Weisen":    "de",
		"Le Comte de Monte-Cristo et les autres":   "fr",
		"Il nome della rosa":                       "it",
		"El amor en los tiempos del cólera":        "es",
		"Het diner van een":                        "nl",
		// One function word says nothing, nor do two languages' together.
		"Der Avalon-Ritus":                 "",
		"The Hobbit":                       "",
		"Die Another Day":                  "",
		"The Ring der Nibelungen and more": "",
		"Sherlock Holmes 2":                "",
		"":                                 "",
	} {
		if got := TitleLanguage(title); got != want {
			t.Errorf("TitleLanguage(%q) = %q, want %q", title, got, want)
		}
	}
}
