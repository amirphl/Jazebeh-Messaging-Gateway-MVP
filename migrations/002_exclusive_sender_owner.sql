CREATE UNIQUE INDEX one_sender_owner ON customer_senders(sender_id)
 WHERE enabled OR inbound_enabled;

DROP INDEX one_inbound_owner;
