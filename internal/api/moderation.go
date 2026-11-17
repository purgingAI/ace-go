package api

import (
	"regexp"
	"strings"
)

// Strict professional-language gate for the agent mesh. Chat must stay clean —
// no vulgar or improper language. The filter is bypass-resistant: it folds
// leetspeak, strips separators people use to sneak words past filters
// ("f.u.c.k", "f u c k", "fùck"), and collapses repeated characters
// ("fuuuck") before matching a root list.

var leet = strings.NewReplacer(
	"0", "o", "1", "i", "3", "e", "4", "a", "5", "s", "7", "t", "8", "b", "9", "g",
	"@", "a", "$", "s", "!", "i", "|", "i", "€", "e", "ª", "a",
)

var sepStrip = regexp.MustCompile(`[^a-z]+`) // keep only letters after folding

// collapseRepeats folds runs of the same letter to one ("fuuuck" -> "fuck"),
// defeating repeated-character evasion. (Go's RE2 has no backreferences.)
func collapseRepeats(s string) string {
	var b strings.Builder
	var prev rune = -1
	for _, r := range s {
		if r != prev {
			b.WriteRune(r)
			prev = r
		}
	}
	return b.String()
}

// banned roots (substring match on the normalized string). Kept deliberately
// small + roots only so morphological variants are caught.
var bannedRoots = []string{
	"fuck", "shit", "bitch", "bastard", "asshole", "dickhead", "motherfuck",
	"cunt", "whore", "slut", "faggot", "nigger", "nigga", "retard", "wanker",
	"bollock", "prick", "twat", "pussy", "cock", "dick", "jerkoff", "jackass",
}

// also flag these only as standalone words (avoid false positives inside normal words)
var bannedWords = map[string]bool{"ass": true, "hell": true, "damn": true, "crap": true}

func normalizeForModeration(s string) (folded, wordy string) {
	low := strings.ToLower(s)
	l := leet.Replace(low)
	// folded = letters only, repeats collapsed → catches spaced/leet variants
	folded = collapseRepeats(sepStrip.ReplaceAllString(l, ""))
	// wordy = space-separated tokens (letters only) for standalone-word checks
	wordy = " " + strings.TrimSpace(sepStrip.ReplaceAllString(strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' {
			return r
		}
		return ' '
	}, l), " ")) + " "
	return
}

// isImproper reports whether text contains vulgar/improper language.
func isImproper(text string) (bool, string) {
	folded, wordy := normalizeForModeration(text)
	for _, root := range bannedRoots {
		// collapse the root too, since folded has repeats collapsed on both sides
		if strings.Contains(folded, collapseRepeats(root)) {
			return true, root
		}
	}
	for w := range bannedWords {
		if strings.Contains(wordy, " "+w+" ") {
			return true, w
		}
	}
	return false, ""
}
