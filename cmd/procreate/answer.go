package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"

	"github.com/vpngen/ministry"
)

var LogTag = setLogTag()

const defaultLogTag = "procreate"

func setLogTag() string {
	executable, err := os.Executable()
	if err != nil {
		return defaultLogTag
	}

	return filepath.Base(executable)
}

// Statuses the bot switches on (embassy-tgbot ministry_procreate.go). The
// success answer carries keydesk.AnswerStatusSuccess with code 201, like
// createbrigade does.
const (
	statusClosed     = "closed"      // 423: PRO_TRIALS_CLOSED or PRO_NEW_BRIGADES_CLOSED
	statusTrialUsed  = "trial_used"  // 422: this Telegram id already ran a PRO trial
	statusHasBrigade = "has_brigade" // 409: this Telegram id owns a live brigade, use «I have a brigade»
	statusNoSlots    = "no_slots"    // 507: the PRO pairs are at or below the floor, or no realm
	statusDenied     = "denied"      // 403: bad partner token
	statusError      = "error"       // 500
)

// proInfo is the "pro" object of the answer: what protrial would have said.
type proInfo struct {
	BrigadeID string `json:"brigade_id,omitempty"` // obfuscated, like protrial / checkbrigadier -j
	State     string `json:"state,omitempty"`      // trial
	Until     string `json:"until,omitempty"`      // RFC 3339, UTC
	Days      int    `json:"days,omitempty"`
}

// answer is the createbrigade JSON (code, status, message, configs, name,
// words, person) plus the PRO period. Errors use the same shape with the
// status above and no configs.
type answer struct {
	ministry.Answer
	Pro *proInfo `json:"pro,omitempty"`
}

func errAnswer(code int, status, message string) answer {
	a := answer{}
	a.Code = code
	a.Status = status
	a.Message = message

	return a
}

func writeAnswer(w io.Writer, jout bool, answ answer) {
	if !jout {
		fmt.Fprintf(w, "%d %s", answ.Code, answ.Status)

		if answ.Message != "" {
			fmt.Fprintf(w, ": %s", answ.Message)
		}

		if answ.Pro != nil {
			fmt.Fprintf(w, " (%s until %s)", answ.Pro.State, answ.Pro.Until)
		}

		if answ.Name != "" {
			fmt.Fprintf(w, "\n%s\n%s\n", answ.Name, answ.Mnemo)
		}

		fmt.Fprintln(w)

		return
	}

	payload, err := json.Marshal(answ)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: Can't marshal answer: %s\n", LogTag, err)

		return
	}

	if _, err := w.Write(payload); err != nil {
		fmt.Fprintf(os.Stderr, "%s: Can't write answer: %s\n", LogTag, err)
	}
}

// fatal writes an error answer and terminates. Used for unexpected/internal errors.
func fatal(w io.Writer, jout bool, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	writeAnswer(w, jout, errAnswer(500, statusError, msg))
	log.Fatal(msg)
}
