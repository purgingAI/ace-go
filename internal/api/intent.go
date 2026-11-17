package api

import (
	"strings"

	"ace/internal/embed"
)

// What kind of message is this?
//
// The referral router used to run on EVERY incoming message, so "Hi" was
// treated as a knowledge request: the graph was asked who owns the topic "hi",
// returned whoever happened to rank first, and the agent replied "I haven't
// worked on this myself — Udita Mishra is the one who has." Nonsense, and it
// made every agent look broken.
//
// Routing is only ever appropriate for a question about work. Everything else —
// greetings, thanks, acknowledgements — the agent answers itself, briefly, as
// the person it speaks for.

// greetings are matched as whole words after normalising.
var greetWords = map[string]bool{
	"hi": true, "hii": true, "hiii": true, "hey": true, "heya": true, "hello": true,
	"yo": true, "hola": true, "salam": true, "salaam": true, "assalam": true,
	"morning": true, "afternoon": true, "evening": true, "gm": true, "gn": true,
	"thanks": true, "thank": true, "thx": true, "ty": true, "cheers": true,
	"ok": true, "okay": true, "k": true, "cool": true, "nice": true, "great": true,
	"sure": true, "yes": true, "no": true, "yep": true, "nope": true, "got": true,
	"bye": true, "later": true, "welcome": true, "np": true, "sorry": true, "oops": true,
}

// SmallTalk reports whether a message is a greeting / acknowledgement rather
// than a question about work. Deliberately conservative: it only fires when
// EVERY content word is social, so a real question that happens to open with
// "hi" is still treated as a question.
func SmallTalk(text string) bool {
	t := strings.TrimSpace(strings.ToLower(text))
	if t == "" {
		return true
	}
	if strings.ContainsAny(t, "?") { // a question mark means they want something
		return false
	}
	words := strings.FieldsFunc(t, func(r rune) bool {
		return !('a' <= r && r <= 'z') && !('0' <= r && r <= '9')
	})
	if len(words) == 0 || len(words) > 6 { // a long message is not small talk
		return len(words) == 0
	}
	social := 0
	for _, w := range words {
		switch {
		case greetWords[w]:
			social++
		case w == "you", w == "u", w == "there", w == "are", w == "how", w == "doing",
			w == "is", w == "it", w == "going", w == "good", w == "all", w == "the", w == "a",
			w == "im", w == "i", w == "am", w == "fine", w == "and", w == "very", w == "much",
			w == "so", w == "well", w == "me", w == "my", w == "your":
			social++ // filler that carries no topic
		}
	}
	return social == len(words)
}

// AskingAboutWork reports whether a message carries enough topical content to
// justify searching the graph for an owner. A referral needs a topic; without
// content words there is nothing to route on.
func AskingAboutWork(text string) bool {
	if SmallTalk(text) {
		return false
	}
	toks := embed.ContentTokens(text)
	n := 0
	for _, t := range toks {
		if len(t) >= 3 && !greetWords[t] {
			n++
		}
	}
	return n >= 2 // at least two real words about something
}
