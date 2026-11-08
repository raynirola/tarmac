-- Acme storefront schema, shared by shop, storefront-api, order-worker and sales-report.
-- Every app runs this whole file on start. It is idempotent and never drops data: the
-- advisory lock serialises concurrent starts, and the sample data is only inserted into
-- empty tables. Keep the copies in all four apps identical.
SELECT pg_advisory_xact_lock(4242001);

CREATE TABLE IF NOT EXISTS products (
  id          serial PRIMARY KEY,
  sku         text NOT NULL UNIQUE,
  name        text NOT NULL,
  category    text NOT NULL DEFAULT 'General',
  description text NOT NULL DEFAULT '',
  price_cents integer NOT NULL CHECK (price_cents >= 0),
  stock       integer NOT NULL DEFAULT 0 CHECK (stock >= 0),
  image_key   text,
  image_type  text,
  created_at  timestamptz NOT NULL DEFAULT now(),
  updated_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS orders (
  id               serial PRIMARY KEY,
  customer_name    text NOT NULL,
  customer_email   text NOT NULL,
  shipping_address text NOT NULL,
  status           text NOT NULL DEFAULT 'pending'
                   CHECK (status IN ('pending', 'paid', 'shipped', 'failed', 'cancelled')),
  total_cents      integer NOT NULL DEFAULT 0 CHECK (total_cents >= 0),
  note             text NOT NULL DEFAULT '',
  created_at       timestamptz NOT NULL DEFAULT now(),
  paid_at          timestamptz,
  shipped_at       timestamptz,
  updated_at       timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS orders_status_idx ON orders (status, id);
CREATE INDEX IF NOT EXISTS orders_created_idx ON orders (created_at);

CREATE TABLE IF NOT EXISTS order_items (
  id               serial PRIMARY KEY,
  order_id         integer NOT NULL REFERENCES orders (id) ON DELETE CASCADE,
  product_id       integer REFERENCES products (id) ON DELETE SET NULL,
  product_name     text NOT NULL,
  unit_price_cents integer NOT NULL CHECK (unit_price_cents >= 0),
  quantity         integer NOT NULL CHECK (quantity > 0)
);
CREATE INDEX IF NOT EXISTS order_items_order_idx ON order_items (order_id);

CREATE TABLE IF NOT EXISTS daily_reports (
  report_date   date PRIMARY KEY,
  partial       boolean NOT NULL DEFAULT false,
  orders_count  integer NOT NULL DEFAULT 0,
  paid_count    integer NOT NULL DEFAULT 0,
  revenue_cents bigint NOT NULL DEFAULT 0,
  items_sold    integer NOT NULL DEFAULT 0,
  top_products  jsonb NOT NULL DEFAULT '[]',
  generated_at  timestamptz NOT NULL DEFAULT now()
);

INSERT INTO products (sku, name, category, description, price_cents, stock)
SELECT * FROM (VALUES
  ('APP-TEE-01',  'Classic Cotton Tee',       'Apparel',    'Heavyweight organic cotton t-shirt with a relaxed fit.', 2400, 120),
  ('APP-HOOD-01', 'Harbor Zip Hoodie',        'Apparel',    'Brushed fleece hoodie with a full-length zip and deep pockets.', 6800, 45),
  ('APP-CAP-01',  'Six-Panel Cap',            'Apparel',    'Washed canvas cap with an adjustable brass buckle.', 2200, 80),
  ('HOM-MUG-01',  'Stoneware Mug',            'Home',       'Hand-glazed 350 ml mug, dishwasher safe.', 1800, 200),
  ('HOM-THR-01',  'Wool Throw Blanket',       'Home',       'Soft merino blend throw, 130 x 170 cm.', 8900, 25),
  ('HOM-CAN-01',  'Cedar & Sage Candle',      'Home',       'Soy wax candle with a 45 hour burn time.', 2600, 60),
  ('OUT-BOT-01',  'Insulated Water Bottle',   'Outdoors',   'Keeps drinks cold for 24 hours, 750 ml.', 3200, 150),
  ('OUT-PCK-01',  'Trail Daypack 20L',        'Outdoors',   'Lightweight recycled nylon pack with a padded laptop sleeve.', 7400, 30),
  ('OUT-LMP-01',  'Rechargeable Camp Lantern','Outdoors',   'USB-C lantern with three brightness levels.', 3900, 4),
  ('STA-NTB-01',  'Dot Grid Notebook',        'Stationery', 'A5 notebook, 160 pages of 100 gsm paper, lay-flat binding.', 1500, 300),
  ('STA-PEN-01',  'Aluminium Ballpoint',      'Stationery', 'Machined aluminium pen with a refillable cartridge.', 2900, 90),
  ('KIT-KNF-01',  'Chef''s Knife 20cm',       'Kitchen',    'High-carbon steel blade with an oak handle.', 9500, 15),
  ('KIT-BRD-01',  'Walnut Cutting Board',     'Kitchen',    'End-grain walnut board, oiled and ready to use.', 5400, 0)
) AS v (sku, name, category, description, price_cents, stock)
WHERE NOT EXISTS (SELECT 1 FROM products);

DO $seed$
DECLARE
  o integer;
  d record;
BEGIN
  IF EXISTS (SELECT 1 FROM orders) OR NOT EXISTS (SELECT 1 FROM products WHERE sku = 'APP-TEE-01') THEN
    RETURN;
  END IF;
  FOR d IN SELECT * FROM (VALUES
      ('Maya Chen',     'maya@example.com',   '12 Harbor St, Portland, OR 97201',   interval '2 days 5 hours',  'APP-TEE-01', 2, 'HOM-MUG-01', 1),
      ('Luis Ortega',   'luis@example.com',   '88 Pine Ave, Austin, TX 78701',      interval '2 days 1 hour',   'OUT-PCK-01', 1, 'OUT-BOT-01', 2),
      ('Priya Natarajan','priya@example.com', '4 Elm Row, Boston, MA 02108',        interval '1 day 8 hours',   'KIT-KNF-01', 1, 'STA-NTB-01', 3),
      ('Tom Becker',    'tom@example.com',    '230 Lake Dr, Chicago, IL 60601',     interval '1 day 3 hours',   'APP-HOOD-01', 1, 'APP-CAP-01', 1),
      ('Ana Souza',     'ana@example.com',    '17 Bay Rd, San Diego, CA 92101',     interval '1 day 1 hour',    'HOM-THR-01', 1, 'HOM-CAN-01', 2),
      ('Kenji Watanabe','kenji@example.com',  '9 Maple Ct, Seattle, WA 98101',      interval '3 hours',         'STA-PEN-01', 2, 'STA-NTB-01', 2)
    ) AS s (name, email, address, age, sku1, qty1, sku2, qty2)
  LOOP
    INSERT INTO orders (customer_name, customer_email, shipping_address, status, created_at, paid_at, shipped_at, updated_at)
    VALUES (d.name, d.email, d.address, 'shipped', now() - d.age, now() - d.age + interval '1 minute',
            now() - d.age + interval '2 hours', now() - d.age + interval '2 hours')
    RETURNING id INTO o;
    INSERT INTO order_items (order_id, product_id, product_name, unit_price_cents, quantity)
    SELECT o, p.id, p.name, p.price_cents, q.qty
    FROM (VALUES (d.sku1, d.qty1), (d.sku2, d.qty2)) AS q (sku, qty) JOIN products p ON p.sku = q.sku;
    UPDATE orders SET total_cents = (SELECT coalesce(sum(unit_price_cents * quantity), 0) FROM order_items WHERE order_id = o)
    WHERE id = o;
  END LOOP;
END
$seed$;
