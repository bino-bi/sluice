curl -s http://localhost:8080/v1/query \
  -H "X-Api-Key: sl_demo_alice.world" \
  -H "Content-Type: application/json" \
  -d '{"sql": "SELECT id, name, price_cents::BIGINT AS cents, CAST(price_cents / 100 AS DECIMAL(10,2)) AS price, DATE '\''2026-01-15'\'' AS listed FROM shop.main.products ORDER BY id", "max_rows": 2, "typed_values": true}'
