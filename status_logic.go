package main

import "time"

type Job struct {
	ID, Token, Kind, Source, Recipient, Body, Type, Status, Verification string
	Correlation                                                          int64
	ProviderID                                                           *int64
	Retry, Validity, Attempts                                            int
	Submitted                                                            *time.Time
	Created                                                              time.Time
}

func terminal(s string) bool {
	return s == "delivered" || s == "failed" || s == "blacklisted" || s == "provider_rejected"
}
func mapStatus(code int) (string, bool) {
	switch code {
	case 0, 2:
		return "delivery_pending", true
	case 1:
		return "delivered", true
	case 3:
		return "failed", true
	case 4:
		return "blacklisted", true
	case 7:
		return "provider_rejected", true
	}
	return "", false
}
func statusTransition(j Job, o Observation, now time.Time, verifyAfter, unknownAfter time.Duration) (state, verification string, delay time.Duration, done bool) {
	state, verification = j.Status, j.Verification
	age := now.Sub(j.Created)
	if j.Submitted != nil {
		age = now.Sub(*j.Submitted)
	}
	delay = time.Minute
	next, known := mapStatus(o.Code)
	if !o.Valid || !known {
		if age >= unknownAfter && !terminal(state) {
			state, verification = "manual_review", "manual_review"
		} else if age >= unknownAfter && terminal(state) && verification != "verified" {
			verification = "manual_review"
		}
		if age >= 2*time.Hour {
			delay = 6 * time.Hour
		} else {
			delay = 5 * time.Minute
		}
		return
	}
	if verification == "verified" && terminal(state) && !terminal(next) {
		delay = 6 * time.Hour
		return
	}
	if terminal(next) {
		if next == state && age >= verifyAfter {
			verification = "verified"
			done = true
		} else {
			verification = "provisional"
			if age >= verifyAfter {
				delay = 5 * time.Minute
			} else {
				delay = min(15*time.Minute, verifyAfter-age)
			}
		}
	} else {
		verification = "provisional"
		switch {
		case age < 5*time.Minute:
			delay = time.Minute
		case age < 30*time.Minute:
			delay = 5 * time.Minute
		case age < 2*time.Hour:
			delay = 15 * time.Minute
		default:
			delay = 30 * time.Minute
		}
		if age >= 48*time.Hour {
			delay = 6 * time.Hour
		}
	}
	state = next
	return
}
