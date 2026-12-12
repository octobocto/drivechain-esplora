-- Thunder reads which withdrawal outputs a bundle can spend, and which bundle
-- a block built, on every block.
CREATE INDEX outputs_unspent_withdrawal_idx
    ON outputs (outpoint) WHERE content_type = 'withdrawal' AND spent_source IS NULL;
CREATE INDEX outputs_bundle_spend_idx ON outputs (spent_height) WHERE spent_kind = 1;
