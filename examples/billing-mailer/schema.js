// The billing schema, the same statements as examples/invoices/schema.py (the invoices
// app owns it). The mailer runs them too, so it works whichever service starts first.
// Every statement is idempotent. Keep the two files in step.

module.exports = [
  `CREATE TABLE IF NOT EXISTS customers (
  id INT AUTO_INCREMENT PRIMARY KEY,
  name VARCHAR(200) NOT NULL,
  email VARCHAR(200) NOT NULL,
  address TEXT NULL,
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
  `CREATE TABLE IF NOT EXISTS invoices (
  id INT AUTO_INCREMENT PRIMARY KEY,
  number VARCHAR(32) NOT NULL UNIQUE,
  customer_id INT NOT NULL,
  status VARCHAR(10) NOT NULL DEFAULT 'draft',
  issue_date DATE NOT NULL,
  due_date DATE NOT NULL,
  tax_rate DECIMAL(5,2) NOT NULL DEFAULT 0,
  notes TEXT NULL,
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  sent_at DATETIME NULL,
  paid_at DATETIME NULL,
  voided_at DATETIME NULL,
  FOREIGN KEY (customer_id) REFERENCES customers(id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
  `CREATE TABLE IF NOT EXISTS line_items (
  id INT AUTO_INCREMENT PRIMARY KEY,
  invoice_id INT NOT NULL,
  position INT NOT NULL DEFAULT 0,
  description VARCHAR(300) NOT NULL,
  quantity DECIMAL(10,2) NOT NULL,
  unit_price DECIMAL(12,2) NOT NULL,
  FOREIGN KEY (invoice_id) REFERENCES invoices(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
  `CREATE TABLE IF NOT EXISTS payments (
  id INT AUTO_INCREMENT PRIMARY KEY,
  payment_id VARCHAR(64) NOT NULL UNIQUE,
  invoice_id INT NOT NULL,
  amount DECIMAL(12,2) NOT NULL,
  card_brand VARCHAR(20) NULL,
  card_last4 CHAR(4) NULL,
  received_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  FOREIGN KEY (invoice_id) REFERENCES invoices(id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
  `CREATE TABLE IF NOT EXISTS emails (
  id INT AUTO_INCREMENT PRIMARY KEY,
  payment_id VARCHAR(64) NULL UNIQUE,
  invoice_id INT NULL,
  to_address VARCHAR(200) NOT NULL,
  subject VARCHAR(300) NOT NULL,
  body TEXT NOT NULL,
  sent_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
  `CREATE OR REPLACE VIEW invoice_totals AS
SELECT i.id AS invoice_id,
  COALESCE(li.subtotal, 0) AS subtotal,
  ROUND(COALESCE(li.subtotal, 0) * i.tax_rate / 100, 2) AS tax,
  COALESCE(li.subtotal, 0) + ROUND(COALESCE(li.subtotal, 0) * i.tax_rate / 100, 2) AS total,
  COALESCE(p.paid, 0) AS paid
FROM invoices i
LEFT JOIN (SELECT invoice_id, SUM(ROUND(quantity * unit_price, 2)) AS subtotal
           FROM line_items GROUP BY invoice_id) li ON li.invoice_id = i.id
LEFT JOIN (SELECT invoice_id, SUM(amount) AS paid
           FROM payments GROUP BY invoice_id) p ON p.invoice_id = i.id`,
];
