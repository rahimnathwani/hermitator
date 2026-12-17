-- Accounts connected through WhatsApp's Agent Platform API instead of as
-- a linked device. Their API key is a user secret named
-- "whatsapp_agent:<account id>"; agent_offset is where the next poll of
-- the API's update buffer starts, -1 before the first.
ALTER TABLE whatsapp_accounts ADD COLUMN transport TEXT NOT NULL DEFAULT 'linked';
ALTER TABLE whatsapp_accounts ADD COLUMN agent_offset INTEGER NOT NULL DEFAULT -1;
