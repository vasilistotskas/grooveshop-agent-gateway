package builderassistant

import "github.com/vasilistotskas/grooveshop-agent-gateway/internal/text"

// The codes the editor reads off a refusal before the stream and off an
// error event in it (.claude/rules/builder-assistant-sse.md).
const (
	codeAssistantUnavailable = "assistant_unavailable"
	codeSessionExpired       = "session_expired"
	codeCannotEdit           = "cannot_edit"
	codeBadRequest           = "bad_request"
	codeRateLimited          = "rate_limited"
	codeBudgetExhausted      = "budget_exhausted"
	codeUnavailable          = "unavailable"
	codeProviderError        = "provider_error"
	codeTurnTimeout          = "turn_timeout"
	codeShuttingDown         = "shutting_down"
	codeTurnFailed           = "turn_failed"
)

// Words the assistant says outside the model's own, by key: a code, or
// one of these.
const (
	msgRefusal    = "refusal"
	msgIncomplete = "incomplete"
)

// messages maps language → key → text: the editor's languages, English
// for any other (messageFor).
var messages = map[string]map[string]string{
	"el": {
		codeAssistantUnavailable: "Ο βοηθός δεν είναι διαθέσιμος για " +
			"αυτό το κατάστημα: δεν έχει ρυθμιστεί πάροχος AI.",
		codeSessionExpired: "Η σύνδεσή σου στον επεξεργαστή έληξε. " +
			"Συνδέσου ξανά.",
		codeCannotEdit: "Ο ρόλος σου στο κατάστημα δεν επιτρέπει " +
			"αλλαγές σε σελίδες.",
		codeBadRequest: "Το αίτημα δεν ήταν έγκυρο. Ανανέωσε τη σελίδα " +
			"και δοκίμασε ξανά.",
		codeRateLimited: "Ο βοηθός δέχεται πολλά αιτήματα αυτή τη " +
			"στιγμή. Δοκίμασε ξανά σε λίγο.",
		codeBudgetExhausted: "Το μηνιαίο όριο AI του καταστήματος " +
			"εξαντλήθηκε.",
		codeUnavailable: "Ο βοηθός δεν είναι διαθέσιμος αυτή τη στιγμή. " +
			"Δοκίμασε ξανά σε λίγο.",
		codeProviderError: "Ο πάροχος AI του καταστήματος απάντησε με " +
			"σφάλμα. Δοκίμασε ξανά.",
		codeTurnTimeout: "Ο βοηθός χρειάστηκε πολύ χρόνο. Δοκίμασε ξανά " +
			"με πιο απλό αίτημα.",
		codeShuttingDown: "Ο βοηθός επανεκκινείται. Δοκίμασε ξανά.",
		codeTurnFailed:   "Κάτι πήγε στραβά. Δοκίμασε ξανά.",
		msgRefusal:       "Δεν μπορώ να βοηθήσω με αυτό το αίτημα.",
		msgIncomplete: "Χρειάστηκα περισσότερα βήματα από όσα " +
			"επιτρέπονται. Δοκίμασε ένα πιο απλό αίτημα.",
	},
	"en": {
		codeAssistantUnavailable: "The assistant is not available for " +
			"this store: no AI provider is set up.",
		codeSessionExpired: "Your editor session has ended. Sign in again.",
		codeCannotEdit:     "Your role in the store does not allow changing pages.",
		codeBadRequest: "That request was not valid. Reload the page and " +
			"try again.",
		codeRateLimited: "The assistant is handling a lot of requests " +
			"right now. Try again in a little while.",
		codeBudgetExhausted: "The store's monthly AI allowance is used up.",
		codeUnavailable: "The assistant is unavailable right now. Try " +
			"again in a little while.",
		codeProviderError: "The store's AI provider answered with an " +
			"error. Try again.",
		codeTurnTimeout: "The assistant took too long. Try again with a " +
			"simpler request.",
		codeShuttingDown: "The assistant is restarting. Try again.",
		codeTurnFailed:   "Something went wrong. Try again.",
		msgRefusal:       "I can't help with that request.",
		msgIncomplete: "That took more steps than I'm allowed. Try a " +
			"simpler request.",
	},
}

// messageFor is key's text in locale's language, else in English.
func messageFor(locale, key string) string {
	if msg, ok := messages[text.BaseLanguage(locale)][key]; ok {
		return msg
	}
	return messages["en"][key]
}
