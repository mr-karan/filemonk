-- Where to send mail from, if anywhere.
--
-- Mail is optional by design: invitations are copyable links and always have
-- been, so an instance with no relay loses password reset and the convenience
-- of delivery, not the ability to onboard anyone.
--
-- Single row, enforced by the primary key rather than by convention: there is
-- one relay, and a second row would be a silent question about which one wins.
CREATE TABLE smtp_config (
	id BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (id),

	host         TEXT NOT NULL,
	port         INT  NOT NULL,
	username     TEXT NOT NULL DEFAULT '',
	from_address TEXT NOT NULL,
	from_name    TEXT NOT NULL DEFAULT 'FileMonk',

	-- starttls | implicit | none. 'none' exists for a relay on localhost and
	-- is a deliberate, visible choice rather than a fallback.
	--
	-- Constrained here as well as in the handler because the consequence of a
	-- fourth value is not a validation error: the sender enables TLS for the
	-- two names it recognises, so anything else would have meant sending the
	-- relay password and every reset token in the clear. The sender now
	-- refuses an unknown mode too; this stops one being stored at all.
	tls_mode TEXT NOT NULL DEFAULT 'starttls'
		CHECK (tls_mode IN ('starttls', 'implicit', 'none')),

	-- The password, sealed by the same keyring that protects storage
	-- credentials, bound to the identity above. Repointing the host at another
	-- server makes the stored password refuse to decrypt rather than being
	-- replayed to it — which is the difference between an attacker who can
	-- edit this row getting a relay and getting the password.
	--
	-- Null together when the relay needs no password.
	format_version INT,
	key_id         TEXT,
	nonce          BYTEA,
	ciphertext     BYTEA,

	updated_by UUID REFERENCES users(id) ON DELETE SET NULL,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
