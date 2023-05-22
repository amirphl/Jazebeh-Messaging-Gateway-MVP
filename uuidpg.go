package main

import "github.com/jackc/pgx/v5/pgtype"

func uuidValue(s string) pgtype.UUID {
	var u pgtype.UUID
	if e := u.Scan(s); e != nil {
		panic("invalid internal UUID")
	}
	return u
}
