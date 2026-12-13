package builderassistant

import (
	"fmt"
	"strings"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/text"
)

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
	// codeReferenceRejected refuses a plan request whose reference breaks
	// a cap (400, before the stream); codeReferenceUnreadable is the
	// store's model not taking its images and codePlanInvalid a plan the
	// model could not make valid (both in the stream).
	codeReferenceRejected   = "reference_rejected"
	codeReferenceUnreadable = "reference_unreadable"
	codePlanInvalid         = "plan_invalid"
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
		codeReferenceUnreadable: "Το μοντέλο AI του καταστήματος (%s) " +
			"δεν δέχτηκε τις εικόνες της αναφοράς. Διάλεξε ένα μοντέλο " +
			"που διαβάζει εικόνες στις ρυθμίσεις AI του καταστήματος.",
		codePlanInvalid: "Ο βοηθός δεν κατάφερε να φτιάξει έγκυρο " +
			"πλάνο από την αναφορά. Δοκίμασε ξανά ή με πιο καθαρή αναφορά.",
		refNothing:      "Η αναφορά δεν έχει ούτε εικόνα ούτε αρχείο HTML.",
		refTooManyImgs:  "Η αναφορά έχει πολλές εικόνες: το πολύ %d.",
		refImageEncoded: "Μια εικόνα της αναφοράς δεν είναι έγκυρη.",
		refImageFormat:  "Οι εικόνες της αναφοράς πρέπει να είναι PNG ή JPEG.",
		refImageBytes: "Μια εικόνα της αναφοράς είναι πολύ μεγάλη: το πολύ " +
			"%d byte.",
		refImageEdge: "Μια εικόνα της αναφοράς είναι πολύ μεγάλη: το πολύ " +
			"%d pixel σε πλάτος και ύψος.",
		refImageBroken: "Μια εικόνα της αναφοράς δεν διαβάζεται.",
		refImageJPEGKind: "Οι εικόνες JPEG της αναφοράς πρέπει να είναι " +
			"απλές (όχι progressive): αποθήκευσέ τες ως PNG.",
		refHTMLBytes: "Το αρχείο HTML της αναφοράς είναι πολύ μεγάλο: το " +
			"πολύ %d byte.",
		refHTMLBroken: "Το αρχείο HTML της αναφοράς δεν διαβάζεται.",
		msgRefusal:    "Δεν μπορώ να βοηθήσω με αυτό το αίτημα.",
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
		codeReferenceUnreadable: "The store's AI model (%s) did not take " +
			"the reference's images. Pick a model that reads images in the " +
			"store's AI settings.",
		codePlanInvalid: "The assistant could not make a valid plan from " +
			"the reference. Try again, or with a clearer reference.",
		refNothing:      "The reference holds neither an image nor an HTML file.",
		refTooManyImgs:  "The reference has too many images: at most %d.",
		refImageEncoded: "An image of the reference is not valid.",
		refImageFormat:  "The reference's images must be PNG or JPEG.",
		refImageBytes: "An image of the reference is too large: at most " +
			"%d bytes.",
		refImageEdge: "An image of the reference is too large: at most %d " +
			"pixels wide and tall.",
		refImageBroken: "An image of the reference cannot be read.",
		refImageJPEGKind: "The reference's JPEG images must be baseline, " +
			"not progressive: save them as PNG.",
		refHTMLBytes: "The reference's HTML file is too large: at most %d " +
			"bytes.",
		refHTMLBroken: "The reference's HTML file cannot be read.",
		msgRefusal:    "I can't help with that request.",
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

// referenceMessage is why a reference was refused, in locale's language,
// naming the cap it passed.
func referenceMessage(locale string, err *referenceError) string {
	msg := messageFor(locale, err.reason)
	if strings.Contains(msg, "%d") {
		return fmt.Sprintf(msg, err.limit)
	}
	return msg
}
