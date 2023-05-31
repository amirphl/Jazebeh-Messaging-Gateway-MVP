package main

import "time"

type Job struct {
	LeaseUntil                                                           time.Time
	Version, Customer                                                    string
	Deadline                                                             *time.Time
	StatusAttempts                                                       int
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
func outsideWindow(deadline *time.Time, start, now time.Time, fallback time.Duration) bool {
	if deadline != nil {
		return !now.Before(*deadline)
	}
	return now.Sub(start) >= fallback
}

func statusTransition(j Job, o Observation, now time.Time, verifyAfter, unknownAfter time.Duration) (state, verification string, delay time.Duration, done bool) {
	state, verification = j.Status, j.Verification
	start := j.Created
	if j.Submitted != nil {
		start = *j.Submitted
	}
	age := now.Sub(start)
	if verification == "manual_review" && terminal(state) {
		return state, verification, 0, true
	}
	next, known := mapStatus(o.Code)
	if verification == "verified" {
		if o.Valid && known && terminal(next) && next != state {
			return state, "manual_review", 0, true
		}
		return state, verification, 0, true
	}
	if outsideWindow(j.Deadline, start, now, unknownAfter) {
		return "manual_review", "manual_review", 0, true
	}
	if !o.Valid || !known {
		return state, verification, time.Minute, false
	}
	if terminal(next) && age >= verifyAfter {
		return next, "verified", 0, true
	}
	return next, "provisional", max(0, verifyAfter-age), false
}
