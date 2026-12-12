CREATE INDEX IF NOT EXISTS follower_orders_broker_order_id_idx
    ON follower_orders (broker_order_id)
    WHERE broker_order_id IS NOT NULL;
