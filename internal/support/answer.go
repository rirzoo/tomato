package support

import (
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/rirzoo/tomato/internal/auth"
	"github.com/rirzoo/tomato/internal/progress"
)

// A stage is the order's status, split where people need a different answer:
// PLACED before and after payment, and READY without and with a rider.
const (
	unpaid        = "unpaid"
	paid          = "paid"
	beingCooked   = "being cooked"
	findingRider  = "finding rider"
	riderAssigned = "rider assigned"
	pickedUp      = "picked up"
	delivered     = "delivered"
	cancelled     = "cancelled"
)

var stageText = map[string]string{
	unpaid:        "is placed and waiting for payment. The restaurant will see it once it is paid.",
	paid:          "is paid and waiting for the restaurant to accept it.",
	beingCooked:   "is being prepared by the restaurant.",
	findingRider:  "is ready at the restaurant, and we are finding a rider for it.",
	riderAssigned: "is ready, and a rider is on the way to the restaurant to collect it.",
	pickedUp:      "has been picked up and is on its way.",
	delivered:     "has been delivered.",
	cancelled:     "was cancelled.",
}

// facts is everything we may say about one order. It is read from Postgres
// once, so the reply's fields and the AI's tool results can't disagree.
type facts struct {
	progress.Progress
	Stage  string
	Reason *Reason // nil if the order isn't late
	Asker  string  // the role of the person asking
}

func stageOf(p progress.Progress) string {
	switch p.Status {
	case "PLACED":
		if p.PromisedAt == nil { // saved at payment
			return unpaid
		}
		return paid
	case "ACCEPTED":
		return beingCooked
	case "READY":
		if p.RiderID == "" {
			return findingRider
		}
		return riderAssigned
	case "PICKED_UP":
		return pickedUp
	case "DELIVERED":
		return delivered
	}
	return cancelled
}

var india = time.FixedZone("IST", 5*3600+1800)

func clock(t time.Time) string { return t.In(india).Format("3:04 PM") }

// plainAnswer needs no AI. It is used when neither Gemini nor Hive has a key,
// works and gives an answer we can trust.
func plainAnswer(f facts) string {
	order := "This order "
	if f.Asker == auth.Customer {
		order = "Your order "
	}
	text := order + stageText[f.Stage]
	switch {
	case f.Stage == cancelled:
		return text + " If it was already paid for, our team has been told to look into the payment."
	case f.Stage == delivered && f.Late:
		text += " It arrived later than we promised, and we're sorry about that."
	case f.Stage != delivered && f.Stage != unpaid && f.ETA != nil:
		text += " It should arrive at about " + clock(*f.ETA) + ", in " + minutes(max(1, minutesUntil(time.Now(), *f.ETA))) + "."
		if f.Late {
			text += " That is later than we first promised, and we're sorry about that."
		}
	}
	if f.Reason != nil && f.Reason.Code != "none" {
		text += " " + f.Reason.Text
	}
	return text
}

// claims lists what an answer may say about an order and the stages in which
// that is true. Checked in this order: matched words are removed, so "on the
// way to the restaurant" isn't also read as "on the way".
var claims = []struct {
	words  *regexp.Regexp
	trueIn []string
}{
	{words(`(on (the|its|their|his|her) way|en route|heading|headed|going|travell?ing) to (the |your )?(restaurant|pick|collect)`), []string{riderAssigned}},
	{words(`on (the|its|their|his|her) way|en route|out for delivery|(heading|headed|coming) (to|towards) you|in transit|being delivered|delivering|rider (now |already )?has (your|the) (food|order)`), []string{pickedUp}},
	// What is still to come: "it should be delivered by 7:45".
	{words(`be delivered`), []string{unpaid, paid, beingCooked, findingRider, riderAssigned, pickedUp}},
	{words(`be (picked up|collected)`), []string{unpaid, paid, beingCooked, findingRider, riderAssigned}},
	{words(`be ready`), []string{unpaid, paid, beingCooked}},
	{words(`delivered|arrived|dropped off|handed over|completed?`), []string{delivered}},
	{words(`picked (\w+ ){0,3}up|collected`), []string{pickedUp, delivered}},
	{words(`cancel\w*`), []string{cancelled}},
	{words(`(being|is|are|still|now|currently) (prepared|cooked|made|cooking|preparing|making)|in the kitchen`), []string{beingCooked}},
	{words(`(is|are|now|still|already) ready|ready (for|and|at|to)`), []string{findingRider, riderAssigned}},
	{words(`ready`), []string{findingRider, riderAssigned, pickedUp, delivered}},
	{words(`(waiting|wait) (for|on) (the |a |your )?payment|unpaid|not (yet )?(been )?paid`), []string{unpaid}},
	{words(`is paid and|(has|been) paid|payment (has been |was |is )?(received|confirmed)`), []string{paid, beingCooked, findingRider, riderAssigned, pickedUp, delivered}},
	{words(`waiting (for|on) the restaurant`), []string{paid}},
	{words(`(is|are|still|currently|now) (waiting for|looking for|finding|searching for) (\w+ ){0,3}riders?`), []string{findingRider}},
	{words(`(rider|driver) (has |is |was )?(now |already )?(been )?(assigned|accepted)|assigned (to )?(a|the|your) (rider|driver)`), []string{riderAssigned, pickedUp, delivered}},
	{words(`accepted`), []string{beingCooked, findingRider, riderAssigned, pickedUp, delivered}},
	{words(`(refund|compensat|reimburs)\w*`), nil}, // never ours to promise
}

func words(pattern string) *regexp.Regexp { return regexp.MustCompile(`\b(` + pattern + `)\b`) }

var number = regexp.MustCompile(`\d+`)

// trusted checks an AI answer against the real stage and against the tool
// results it was given. It doesn't understand negation: "has not been
// delivered yet" is refused too. That is on purpose, since a refusal only means
// the plain answer is sent, while a mistake would tell someone a false status.
func trusted(answer, stage, toolResults string) bool {
	text := strings.NewReplacer("_", " ", "*", "").Replace(strings.ToLower(answer))
	text = strings.Join(strings.Fields(text), " ")
	if text == "" {
		return false
	}
	for _, r := range text {
		if unicode.IsLetter(r) && r > unicode.MaxASCII {
			return false // another language: these checks can't read it
		}
	}
	for _, c := range claims {
		if c.words.MatchString(text) {
			if !slices.Contains(c.trueIn, stage) {
				return false
			}
			text = c.words.ReplaceAllString(text, "…")
		}
	}
	// Every time or number of minutes must come from us.
	known := number.FindAllString(toolResults, -1)
	for _, n := range number.FindAllString(answer, -1) {
		if !slices.Contains(known, n) {
			return false
		}
	}
	return true
}
