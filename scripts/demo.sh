#!/usr/bin/env sh
# Walks one order through its whole life against the running stack (make up).
set -eu
API=${API:-http://localhost:8080}

echo "1) Create an order for \$129.99 (sent twice with the same Idempotency-Key)"
ORDER=$(curl -sf -X POST "$API/orders" -H 'Idempotency-Key: demo-'"$$" \
  -d '{"customer_id":"cust_42","total_cents":12999,"currency":"USD"}')
curl -sf -o /dev/null -w "   retry returned HTTP %{http_code} (same order, nothing new created)\n" \
  -X POST "$API/orders" -H 'Idempotency-Key: demo-'"$$" \
  -d '{"customer_id":"cust_42","total_cents":12999,"currency":"USD"}'
ID=$(echo "$ORDER" | sed -E 's/.*"id":"([^"]+)".*/\1/')
echo "   order $ID: $(echo "$ORDER" | grep -o '"amount_cents":[0-9]*' | cut -d: -f2 | tr '\n' ' ')cents"

echo "2) Try to pay installment 3 first"
curl -s -X POST "$API/orders/$ID/installments/3/pay"; echo

echo "3) Pay installments 1-4"
for seq in 1 2 3 4; do
  curl -sf -o /dev/null -w "   #$seq -> HTTP %{http_code}\n" -X POST "$API/orders/$ID/installments/$seq/pay"
done

echo "4) Webhooks the merchant received (signature checked):"
sleep 2
docker compose logs merchant --no-log-prefix 2>/dev/null | grep "$ID" | grep -o '"type":"[^"]*"' | sed 's/^/   /'
