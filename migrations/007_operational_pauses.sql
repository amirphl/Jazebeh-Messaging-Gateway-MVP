CREATE TABLE operational_pauses (
 singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
 admission boolean NOT NULL DEFAULT false,
 inbound boolean NOT NULL DEFAULT false
);
INSERT INTO operational_pauses DEFAULT VALUES;

-- Only the gateway leader updates this small, non-sensitive status snapshot.
CREATE TABLE gateway_activity (
 singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
 observed_at timestamptz NOT NULL DEFAULT now(),
 sending_enabled boolean NOT NULL,
 inbound_enabled boolean NOT NULL,
 admission_open boolean NOT NULL
);
