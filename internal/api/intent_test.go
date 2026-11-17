package api

import "testing"

func TestSmallTalkAndWorkIntent(t *testing.T) {
	small := []string{"Hi", "hi", "hey", "Hello!", "thanks", "Thank you", "ok cool",
		"gm", "How are you", "yes", "bye", "  "}
	for _, s := range small {
		if !SmallTalk(s) {
			t.Errorf("SmallTalk(%q) = false, want true", s)
		}
		if AskingAboutWork(s) {
			t.Errorf("AskingAboutWork(%q) = true, want false — this is what routed 'Hi' to a random owner", s)
		}
	}
	work := []string{
		"Do you know anything about pos eco system?",
		"how is the aani openbanking integration wired up",
		"who set up the settlement retry mechanism",
		"hi, can you explain the incentive engine reserve flow",
	}
	for _, s := range work {
		if SmallTalk(s) {
			t.Errorf("SmallTalk(%q) = true, want false", s)
		}
		if !AskingAboutWork(s) {
			t.Errorf("AskingAboutWork(%q) = false, want true", s)
		}
	}
}
