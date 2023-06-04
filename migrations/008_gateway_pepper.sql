-- Only gateway migrations initialize this verifier. The console has read access.
CREATE TABLE gateway_pepper_check (
 singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
 verifier bytea NOT NULL CHECK(octet_length(verifier)=32)
);
