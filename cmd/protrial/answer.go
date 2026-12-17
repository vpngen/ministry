package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
)

var LogTag = setLogTag()

const defaultLogTag = "protrial"

func setLogTag() string {
	executable, err := os.Executable()
	if err != nil {
		return defaultLogTag
	}

	return filepath.Base(executable)
}

// Statuses the bot switches on (embassy-tgbot ministry_pro.go).
const (
	statusTrial            = "trial"              // 200
	statusPaid             = "paid"               // 200: VIP brigade, first month free
	statusNotFound         = "not_found"          // 404
	statusDeleted          = "deleted"            // 410
	statusAlreadyActive    = "already_active"     // 409
	statusTrialUsed        = "trial_used"         // 422
	statusOtherTrialActive = "other_trial_active" // 429
	statusClosed           = "closed"             // 423
	statusError            = "error"              // 500
)

// answer is the JSON payload for -j mode.
type answer struct {
	Code      int    `json:"code"`
	Status    string `json:"status"`
	Message   string `json:"message,omitempty"`
	BrigadeID string `json:"brigade_id,omitempty"` // obfuscated, like checkbrigadier -j
	State     string `json:"state,omitempty"`      // trial | paid (also on already_active)
	Until     string `json:"until,omitempty"`      // RFC 3339, UTC
	Days      int    `json:"days,omitempty"`
	VIP       bool   `json:"vip,omitempty"`
}

func writeAnswer(w io.Writer, jout bool, answ answer) {
	if !jout {
		fmt.Fprintf(w, "%d %s", answ.Code, answ.Status)
		if answ.Message != "" {
			fmt.Fprintf(w, ": %s", answ.Message)
		}
		if answ.Until != "" {
			fmt.Fprintf(w, " (%s until %s)", answ.State, answ.Until)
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
	writeAnswer(w, jout, answer{Code: 500, Status: statusError, Message: msg})
	log.Fatal(msg)
}
