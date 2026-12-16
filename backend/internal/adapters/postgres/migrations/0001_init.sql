-- 0001_init.sql — DUC-35 spike schema (versioned SQL is the source of truth; no AutoMigrate).
-- Every ledger-owned reference includes ledger_id so a bad query cannot link ledgers.
-- Synthetic data only: no production authentication exists in this spike.

CREATE TABLE principals (
    id          text PRIMARY KEY
);

CREATE TABLE ledgers (
    id                  uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    owner_id            text NOT NULL REFERENCES principals (id),
    revision            bigint NOT NULL DEFAULT 0 CHECK (revision >= 0),
    business_day        date NOT NULL,
    next_account_serial bigint NOT NULL DEFAULT 4 CHECK (next_account_serial > 0),
    created_at          timestamptz NOT NULL DEFAULT now()
);

-- One private ledger per user (design: start with one private ledger per owner).
CREATE UNIQUE INDEX ledgers_owner_unique ON ledgers (owner_id);

CREATE TABLE accounts (
    ledger_id       uuid NOT NULL REFERENCES ledgers (id),
    id              text NOT NULL,
    serial          bigint NOT NULL CHECK (serial > 0),
    label           text NOT NULL,
    type            text NOT NULL CHECK (type IN ('cash', 'bank', 'ewallet')),
    opening_balance bigint NOT NULL,
    icon            text NOT NULL,
    tone            text NOT NULL,
    note            text NOT NULL DEFAULT '',
    archived        boolean NOT NULL DEFAULT false,
    PRIMARY KEY (ledger_id, id)
);

CREATE TABLE categories (
    ledger_id  uuid NOT NULL REFERENCES ledgers (id),
    id         text NOT NULL,
    type       text NOT NULL CHECK (type IN ('expense', 'income')),
    parent_id  text,
    value      text NOT NULL,
    icon       text NOT NULL,
    tone       text NOT NULL,
    "order"    bigint NOT NULL,
    archived   boolean NOT NULL DEFAULT false,
    PRIMARY KEY (ledger_id, id),
    FOREIGN KEY (ledger_id, parent_id) REFERENCES categories (ledger_id, id)
);

-- Canonical ledger rows. amount is signed as in the v1 DTO (expense < 0, income/transfer > 0).
CREATE TABLE entries (
    ledger_id        uuid NOT NULL REFERENCES ledgers (id),
    id               text NOT NULL,
    kind             text NOT NULL CHECK (kind IN ('income', 'expense', 'transfer')),
    account_id       text NOT NULL,
    target_id        text,
    category_id      text,
    fee_category_id  text,
    amount           bigint NOT NULL CHECK (amount <> 0),
    fee              bigint NOT NULL DEFAULT 0 CHECK (fee >= 0),
    name             text NOT NULL,
    icon             text NOT NULL,
    note             text NOT NULL DEFAULT '',
    entry_date       date NOT NULL,
    created_at       timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (ledger_id, id),
    FOREIGN KEY (ledger_id, account_id) REFERENCES accounts (ledger_id, id),
    FOREIGN KEY (ledger_id, target_id) REFERENCES accounts (ledger_id, id),
    FOREIGN KEY (ledger_id, category_id) REFERENCES categories (ledger_id, id),
    FOREIGN KEY (ledger_id, fee_category_id) REFERENCES categories (ledger_id, id),
    CHECK (kind <> 'transfer' OR (target_id IS NOT NULL AND account_id <> target_id))
);

-- Ledger-scoped command receipts. The key is unique per ledger only.
-- response holds the exact serialized CommandResult so a replay is byte-identical.
CREATE TABLE command_receipts (
    ledger_id       uuid NOT NULL REFERENCES ledgers (id),
    idempotency_key text NOT NULL CHECK (char_length(idempotency_key) BETWEEN 1 AND 128),
    command_hash    text NOT NULL,
    revision        bigint NOT NULL,
    response        bytea NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (ledger_id, idempotency_key)
);

-- Idempotent synthetic seed for one private ledger. Returns the ledger id.
-- Repeated calls return the existing ledger and never change its revision or business day.
CREATE FUNCTION moneko_seed_ledger(p_owner text, p_business_day date)
RETURNS uuid
LANGUAGE plpgsql
AS $$
DECLARE
    v_ledger uuid;
BEGIN
    INSERT INTO principals (id) VALUES (p_owner) ON CONFLICT (id) DO NOTHING;
    SELECT l.id INTO v_ledger FROM ledgers l WHERE l.owner_id = p_owner FOR UPDATE;
    IF v_ledger IS NULL THEN
        INSERT INTO ledgers (owner_id, business_day) VALUES (p_owner, p_business_day)
            RETURNING id INTO v_ledger;

        INSERT INTO accounts (ledger_id, id, serial, label, type, opening_balance, icon, tone, note) VALUES
            (v_ledger, 'cash-1',   1, 'Tiền mặt',    'cash',     1630000,  'Banknote',   'green', ''),
            (v_ledger, 'bank-1',   2, 'Ngân hàng',   'bank',     20350000, 'Landmark',   'blue',  ''),
            (v_ledger, 'wallet-1', 3, 'Ví điện tử',  'ewallet',  2120000,  'Smartphone', 'oat',  '');

        -- Approved category fixture (src/mocks/category-fixtures.ts), same order.
        INSERT INTO categories (ledger_id, id, type, parent_id, value, icon, tone, "order") VALUES
            (v_ledger, 'e01', 'expense', NULL, 'Ăn uống', 'Utensils', 'amber', 0),
            (v_ledger, 'e011', 'expense', 'e01', 'Bữa ăn', 'Utensils', 'amber', 0),
            (v_ledger, 'e012', 'expense', 'e01', 'Đồ uống', 'Coffee', 'amber', 1),
            (v_ledger, 'e013', 'expense', 'e01', 'Ăn vặt', 'Cookie', 'amber', 2),
            (v_ledger, 'e02', 'expense', NULL, 'Sinh hoạt', 'House', 'oat', 1),
            (v_ledger, 'e021', 'expense', 'e02', 'Nhà ở', 'House', 'oat', 0),
            (v_ledger, 'e022', 'expense', 'e02', 'Điện nước', 'Zap', 'oat', 1),
            (v_ledger, 'e023', 'expense', 'e02', 'Internet', 'Wifi', 'oat', 2),
            (v_ledger, 'e03', 'expense', NULL, 'Di chuyển', 'Car', 'blue', 2),
            (v_ledger, 'e031', 'expense', 'e03', 'Xăng xe', 'Fuel', 'blue', 0),
            (v_ledger, 'e032', 'expense', 'e03', 'Gửi xe', 'ParkingSquare', 'blue', 1),
            (v_ledger, 'e033', 'expense', 'e03', 'Phương tiện', 'Car', 'blue', 2),
            (v_ledger, 'e04', 'expense', NULL, 'Mua sắm', 'ShoppingBag', 'pink', 3),
            (v_ledger, 'e041', 'expense', 'e04', 'Thời trang', 'Shirt', 'pink', 0),
            (v_ledger, 'e042', 'expense', 'e04', 'Đồ dùng', 'Package', 'pink', 1),
            (v_ledger, 'e043', 'expense', 'e04', 'Công nghệ', 'Laptop', 'pink', 2),
            (v_ledger, 'e05', 'expense', NULL, 'Sức khỏe', 'HeartPulse', 'green', 4),
            (v_ledger, 'e051', 'expense', 'e05', 'Y tế', 'HeartPulse', 'green', 0),
            (v_ledger, 'e052', 'expense', 'e05', 'Thể thao', 'Dumbbell', 'green', 1),
            (v_ledger, 'e06', 'expense', NULL, 'Giáo dục', 'BookOpen', 'blue', 5),
            (v_ledger, 'e061', 'expense', 'e06', 'Sách', 'BookOpen', 'blue', 0),
            (v_ledger, 'e062', 'expense', 'e06', 'Khóa học', 'GraduationCap', 'blue', 1),
            (v_ledger, 'e07', 'expense', NULL, 'Giải trí', 'Gamepad2', 'amber', 6),
            (v_ledger, 'e071', 'expense', 'e07', 'Sở thích', 'Gamepad2', 'amber', 0),
            (v_ledger, 'e072', 'expense', 'e07', 'Du lịch', 'Plane', 'amber', 1),
            (v_ledger, 'e073', 'expense', 'e07', 'Dịch vụ đăng ký', 'Calendar', 'amber', 2),
            (v_ledger, 'e08', 'expense', NULL, 'Cá nhân', 'User', 'pink', 7),
            (v_ledger, 'e081', 'expense', 'e08', 'Chăm sóc bản thân', 'User', 'pink', 0),
            (v_ledger, 'e082', 'expense', 'e08', 'Gia đình', 'Users', 'pink', 1),
            (v_ledger, 'e083', 'expense', 'e08', 'Quà tặng', 'Gift', 'pink', 2),
            (v_ledger, 'e09', 'expense', NULL, 'Thú cưng', 'PawPrint', 'oat', 8),
            (v_ledger, 'e091', 'expense', 'e09', 'Thức ăn', 'Utensils', 'oat', 0),
            (v_ledger, 'e092', 'expense', 'e09', 'Chăm sóc', 'PawPrint', 'oat', 1),
            (v_ledger, 'e10', 'expense', NULL, 'Chi tiêu khác', 'Wallet', 'blue', 9),
            (v_ledger, 'e101', 'expense', 'e10', 'Phí tài chính', 'CreditCard', 'blue', 0),
            (v_ledger, 'e102', 'expense', 'e10', 'Khác', 'Wallet', 'blue', 1),
            (v_ledger, 'i01', 'income', NULL, 'Công việc', 'Briefcase', 'green', 0),
            (v_ledger, 'i011', 'income', 'i01', 'Lương', 'Briefcase', 'green', 0),
            (v_ledger, 'i012', 'income', 'i01', 'Thưởng', 'Gift', 'green', 1),
            (v_ledger, 'i02', 'income', NULL, 'Thu nhập thêm', 'Wallet', 'blue', 1),
            (v_ledger, 'i021', 'income', 'i02', 'Làm thêm', 'Briefcase', 'blue', 0),
            (v_ledger, 'i022', 'income', 'i02', 'Kinh doanh', 'ShoppingBag', 'blue', 1),
            (v_ledger, 'i03', 'income', NULL, 'Đầu tư', 'TrendingUp', 'green', 2),
            (v_ledger, 'i031', 'income', 'i03', 'Tiền lãi', 'Coins', 'green', 0),
            (v_ledger, 'i032', 'income', 'i03', 'Lợi nhuận', 'TrendingUp', 'green', 1),
            (v_ledger, 'i04', 'income', NULL, 'Thu nhập khác', 'Gift', 'oat', 3),
            (v_ledger, 'i041', 'income', 'i04', 'Quà tặng', 'Gift', 'oat', 0),
            (v_ledger, 'i042', 'income', 'i04', 'Hỗ trợ', 'Banknote', 'oat', 1);

        -- Approved synthetic history (src/mocks/fixtures.ts seedRows).
        INSERT INTO entries (ledger_id, id, kind, account_id, category_id, amount, name, icon, note, entry_date) VALUES
            (v_ledger, 'seed-tx-1', 'expense', 'cash-1',   'e012', -45000,   'Đồ uống', 'Coffee',      'Cà phê sáng',  DATE '2026-12-04'),
            (v_ledger, 'seed-tx-2', 'expense', 'cash-1',   'e011', -85000,   'Bữa ăn', 'Utensils',     'Ăn trưa',      DATE '2026-12-04'),
            (v_ledger, 'seed-tx-3', 'expense', 'bank-1',   'e041', -350000,  'Thời trang', 'ShoppingBag', '',         DATE '2026-12-03'),
            (v_ledger, 'seed-tx-4', 'expense', 'wallet-1', 'e03',  -120000,  'Di chuyển', 'Car',          '',          DATE '2026-12-02'),
            (v_ledger, 'seed-tx-5', 'income',  'bank-1',   'i011', 20000000, 'Lương', 'Briefcase',     'Lương tháng 12', DATE '2026-12-01');
    END IF;
    RETURN v_ledger;
END;
$$;
