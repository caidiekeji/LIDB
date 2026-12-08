-- LIDB 示例库：一个典型 Web 项目（会员 + 员工 + 商品 + 订单 + 支付 + 日志）
-- 适配 LIDB 0.12 的 SQL 子集：JOIN / 子查询 / 派生表 / 窗口函数 / HAVING /
-- 复合索引 / ANALYZE + EXPLAIN 都可用；一条请求一条语句，脚本由前端或客户端拆开执行。
-- DATE / TIMESTAMP 是真类型：非法日期（2 月 30 日）写入即报错，值规范成 ISO 文本，
-- 字符串序即日期序，可直接 BETWEEN 比较。
-- DECIMAL 是定点数：内部按 1e6 标度整数存放，加减乘除与 SUM/AVG 精确到 6 位，
-- 不会出现 0.1 + 0.2 = 0.30000000000000004。
-- NOT NULL / UNIQUE / CHECK / FOREIGN KEY(RESTRICT) 全部强制，不是声明摆设。

-- 1. 清空（可重复执行）
DROP TABLE IF EXISTS payments;
DROP TABLE IF EXISTS order_items;
DROP TABLE IF EXISTS orders;
DROP TABLE IF EXISTS products;
DROP TABLE IF EXISTS login_logs;
DROP TABLE IF EXISTS user_roles;
DROP TABLE IF EXISTS roles;
DROP TABLE IF EXISTS employees;
DROP TABLE IF EXISTS departments;
DROP TABLE IF EXISTS users;

-- 2. 部门
CREATE TABLE departments (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  manager_id TEXT,
  parent_id TEXT,
  created_at TEXT
);

-- 3. 员工信息
CREATE TABLE employees (
  id TEXT PRIMARY KEY,
  emp_no TEXT UNIQUE NOT NULL,
  name TEXT NOT NULL,
  gender TEXT,
  phone TEXT,
  email TEXT,
  dept_id TEXT,
  title TEXT,
  hire_date TEXT,
  salary INT,
  status TEXT
);

-- 4. 会员/账号
CREATE TABLE users (
  id TEXT PRIMARY KEY,
  email TEXT UNIQUE NOT NULL,
  phone TEXT,
  nickname TEXT,
  password_hash TEXT,
  status TEXT,
  created_at TEXT,
  last_login_at TEXT,
  points INT
);

-- 5. 角色与关联
CREATE TABLE roles (
  id TEXT PRIMARY KEY,
  code TEXT UNIQUE NOT NULL,
  name TEXT,
  remark TEXT,
  created_at TEXT
);

CREATE TABLE user_roles (
  id TEXT PRIMARY KEY,
  user_id TEXT,
  role_id TEXT,
  granted_at TEXT
);

-- 6. 商品
CREATE TABLE products (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  category TEXT,
  price DECIMAL(10,2),
  stock INT,
  on_sale BOOL,
  created_at TEXT
);

-- 7. 订单与明细
CREATE TABLE orders (
  id TEXT PRIMARY KEY,
  order_no TEXT UNIQUE NOT NULL,
  user_id TEXT,
  total_amount DECIMAL(10,2),
  status TEXT,
  created_at TEXT,
  paid_at TEXT
);

CREATE TABLE order_items (
  id TEXT PRIMARY KEY,
  order_id TEXT,
  product_id TEXT,
  qty INT,
  unit_price DECIMAL(10,2),
  subtotal DECIMAL(10,2)
);

-- 8. 登录日志
CREATE TABLE login_logs (
  id TEXT PRIMARY KEY,
  user_id TEXT,
  ip TEXT,
  user_agent TEXT,
  result TEXT,
  created_at TEXT
);

-- 9. 二级索引（LIDB 支持 CREATE INDEX，单列等值/排序走索引）
CREATE INDEX employees_dept_id ON employees (dept_id);
CREATE INDEX orders_user_id ON orders (user_id);
CREATE INDEX orders_status ON orders (status);
CREATE INDEX order_items_order_id ON order_items (order_id);
CREATE INDEX login_logs_user_id ON login_logs (user_id);

-- 10. 数据
INSERT INTO departments (id, name, manager_id, parent_id, created_at) VALUES
  ('d01', '技术部', 'e001', '', '2019-03-01 09:00:00'),
  ('d02', '产品部', 'e005', '', '2019-03-01 09:00:00'),
  ('d03', '市场部', 'e007', '', '2020-06-15 09:00:00'),
  ('d04', '人事行政', 'e010', '', '2019-03-01 09:00:00'),
  ('d05', '财务部', 'e011', '', '2020-01-02 09:00:00'),
  ('d06', '客户成功', 'e012', 'd03', '2022-09-01 09:00:00');

INSERT INTO employees (id, emp_no, name, gender, phone, email, dept_id, title, hire_date, salary, status) VALUES
  ('e001', 'E1001', '陈志远', '男', '13800000001', 'chenzhiyuan@example.com', 'd01', '技术总监', '2019-03-01', 42000, '在职'),
  ('e002', 'E1002', '李思远', '男', '13800000002', 'lisiyuan@example.com', 'd01', '后端工程师', '2020-07-13', 26000, '在职'),
  ('e003', 'E1003', '王雨桐', '女', '13800000003', 'wangyutong@example.com', 'd01', '前端工程师', '2021-04-06', 23000, '在职'),
  ('e004', 'E1004', '赵子昂', '男', '13800000004', 'zhaozhang@example.com', 'd01', '测试工程师', '2023-02-20', 18000, '试用'),
  ('e005', 'E1005', '周敏', '女', '13800000005', 'zhoumin@example.com', 'd02', '产品经理', '2020-05-11', 28000, '在职'),
  ('e006', 'E1006', '吴浩然', '男', '13800000006', 'wuhaoran@example.com', 'd02', '产品助理', '2024-03-04', 12000, '在职'),
  ('e007', 'E1007', '郑雅琴', '女', '13800000007', 'zhengyaiqin@example.com', 'd03', '市场经理', '2020-06-15', 25000, '在职'),
  ('e008', 'E1008', '孙博文', '男', '13800000008', 'sunbowen@example.com', 'd03', '内容运营', '2022-08-01', 15000, '在职'),
  ('e009', 'E1009', '林晓彤', '女', '13800000009', 'linxiaotong@example.com', 'd03', '投放专员', '2023-11-13', 13000, '在职'),
  ('e010', 'E1010', '何静', '女', '13800000010', 'hejing@example.com', 'd04', '人事经理', '2019-03-01', 22000, '在职'),
  ('e011', 'E1011', '马丽娜', '女', '13800000011', 'malina@example.com', 'd05', '财务主管', '2020-01-02', 24000, '在职'),
  ('e012', 'E1012', '徐天成', '男', '13800000012', 'xutiancheng@example.com', 'd06', '客户成功经理', '2022-09-01', 20000, '在职'),
  ('e013', 'E1013', '邓嘉伟', '男', '13800000013', 'dengjiawei@example.com', 'd01', '运维工程师', '2021-10-18', 21000, '离职'),
  ('e014', 'E1014', '苏婉清', '女', '13800000014', 'suwanqing@example.com', 'd04', '招聘专员', '2024-07-01', 11000, '试用');

INSERT INTO users (id, email, phone, nickname, password_hash, status, created_at, last_login_at, points) VALUES
  ('u001', 'zhangwei@example.com', '13900000001', '张伟', '5f4dcc3b5aa765d61d8327deb882cf99', 'active', '2023-01-12 10:22:31', '2026-12-08 21:10:02', 1280),
  ('u002', 'liufang@example.com', '13900000002', '刘芳', '25d55ad283aa400af464c76d713c07ad', 'active', '2023-02-08 15:41:09', '2026-12-09 09:02:44', 640),
  ('u003', 'chenjie@example.com', '13900000003', '陈杰', 'e10adc3949ba59abbe56e057f20f883e', 'active', '2023-03-19 08:05:12', '2026-12-06 18:33:20', 3200),
  ('u004', 'yangli@example.com', '13900000004', '杨丽', 'd8578edf8458ce06fbc5bb76a58c5ca4', 'disabled', '2023-05-02 12:00:00', '2025-11-20 11:45:00', 120),
  ('u005', 'huangqiang@example.com', '13900000005', '黄强', '96e79218965eb72c92a549dd5a330112', 'active', '2023-07-21 19:28:47', '2026-12-07 08:15:33', 860),
  ('u006', 'wuxia@example.com', '13900000006', '吴霞', 'f25a2fc72690b780b2a14e140ef6a9e0', 'active', '2024-01-09 09:14:05', '2026-12-09 10:20:11', 150),
  ('u007', 'zhouyong@example.com', '13900000007', '周勇', '8d788385431273d11e8b43bb78f3aa41', 'active', '2024-04-17 22:03:51', '2026-12-05 20:01:09', 2400),
  ('u008', 'xuting@example.com', '13900000008', '徐婷', '6f6c1b0f1f92c9c5ad4b9a2f0d1e8b7c', 'active', '2024-09-30 07:58:16', '2026-12-08 13:27:40', 75),
  ('u009', 'machao@example.com', '13900000009', '马超', '3c59dc048e8850243be8079a5c74d079', 'pending', '2026-12-01 16:40:00', '', 0),
  ('u010', 'sunyu@example.com', '13900000010', '孙宇', 'b6d767d2f8ed5d21a44b0e5886680cb9', 'active', '2026-06-14 11:11:11', '2026-12-09 07:44:52', 420);

INSERT INTO roles (id, code, name, remark, created_at) VALUES
  ('r01', 'admin', '超级管理员', '全部权限，含密钥管理', '2023-01-01 00:00:00'),
  ('r02', 'editor', '内容编辑', '商品与文章的内容维护', '2023-01-01 00:00:00'),
  ('r03', 'sales', '销售', '查看订单与客户，可开单', '2023-01-01 00:00:00'),
  ('r04', 'support', '客服', '查看订单，处理售后', '2023-01-01 00:00:00'),
  ('r05', 'viewer', '只读', '仅看报表', '2023-01-01 00:00:00');

INSERT INTO user_roles (id, user_id, role_id, granted_at) VALUES
  ('ur01', 'u001', 'r01', '2023-01-12 10:30:00'),
  ('ur02', 'u002', 'r04', '2023-02-08 16:00:00'),
  ('ur03', 'u003', 'r03', '2023-03-19 09:00:00'),
  ('ur04', 'u003', 'r02', '2023-06-01 10:00:00'),
  ('ur05', 'u005', 'r03', '2023-07-22 09:10:00'),
  ('ur06', 'u006', 'r05', '2024-01-09 10:00:00'),
  ('ur07', 'u007', 'r02', '2024-04-18 09:00:00'),
  ('ur08', 'u007', 'r03', '2024-05-06 14:20:00'),
  ('ur09', 'u008', 'r04', '2024-10-01 08:00:00'),
  ('ur10', 'u010', 'r05', '2026-06-15 09:30:00');

INSERT INTO products (id, name, category, price, stock, on_sale, created_at) VALUES
  ('p001', '轻量云服务器 2C4G', '云服务器', 199.0, 120, TRUE, '2024-01-05 10:00:00'),
  ('p002', '轻量云服务器 4C8G', '云服务器', 399.0, 60, TRUE, '2024-01-05 10:00:00'),
  ('p003', '对象存储 500G 年包', '存储', 299.0, 200, TRUE, '2024-02-11 10:00:00'),
  ('p004', 'CDN 流量包 1TB', '网络', 158.0, 500, TRUE, '2024-03-02 10:00:00'),
  ('p005', 'MySQL 托管实例 4C8G', '数据库', 899.0, 30, TRUE, '2024-04-18 10:00:00'),
  ('p006', 'Redis 缓存实例 2G', '数据库', 168.0, 45, FALSE, '2024-04-18 10:00:00'),
  ('p007', 'SSL 证书 单域名', '安全', 68.0, 999, TRUE, '2024-06-01 10:00:00'),
  ('p008', 'WAF 防护 基础版', '安全', 588.0, 20, TRUE, '2024-07-09 10:00:00'),
  ('p009', '短信包 1 万条', '消息', 480.0, 150, TRUE, '2024-09-15 10:00:00'),
  ('p010', '日志服务 3TB 年包', '可观测', 1299.0, 12, FALSE, '2025-02-20 10:00:00');

INSERT INTO orders (id, order_no, user_id, total_amount, status, created_at, paid_at) VALUES
  ('o001', 'NO20261101001', 'u001', 598.0, 'paid', '2026-11-01 10:12:00', '2026-11-01 10:13:20'),
  ('o002', 'NO20261103002', 'u003', 899.0, 'done', '2026-11-03 14:30:00', '2026-11-03 14:31:11'),
  ('o003', 'NO20261105003', 'u002', 158.0, 'done', '2026-11-05 09:05:00', '2026-11-05 09:06:02'),
  ('o004', 'NO20261112004', 'u005', 2334.0, 'paid', '2026-11-12 20:18:00', '2026-11-12 20:19:40'),
  ('o005', 'NO20261120005', 'u007', 480.0, 'shipped', '2026-11-20 11:40:00', '2026-11-20 11:41:05'),
  ('o006', 'NO20261125006', 'u001', 68.0, 'done', '2026-11-25 16:02:00', '2026-11-25 16:02:51'),
  ('o007', 'NO20261128007', 'u008', 299.0, 'refunded', '2026-11-28 08:22:00', '2026-11-28 08:23:30'),
  ('o008', 'NO20261201008', 'u006', 199.0, 'pending', '2026-12-01 13:10:00', ''),
  ('o009', 'NO20261203009', 'u010', 1299.0, 'paid', '2026-12-03 19:55:00', '2026-12-03 19:56:12'),
  ('o010', 'NO20261205010', 'u003', 452.0, 'shipped', '2026-12-05 10:00:00', '2026-12-05 10:01:44'),
  ('o011', 'NO20261208011', 'u005', 199.0, 'pending', '2026-12-08 21:30:00', ''),
  ('o012', 'NO20261209012', 'u002', 588.0, 'paid', '2026-12-09 08:12:00', '2026-12-09 08:13:09');

INSERT INTO order_items (id, order_id, product_id, qty, unit_price, subtotal) VALUES
  ('oi001', 'o001', 'p002', 1, 399.0, 399.0),
  ('oi002', 'o001', 'p001', 1, 199.0, 199.0),
  ('oi003', 'o002', 'p005', 1, 899.0, 899.0),
  ('oi004', 'o003', 'p004', 1, 158.0, 158.0),
  ('oi005', 'o004', 'p008', 1, 588.0, 588.0),
  ('oi006', 'o004', 'p005', 1, 899.0, 899.0),
  ('oi007', 'o004', 'p003', 1, 299.0, 299.0),
  ('oi008', 'o004', 'p009', 1, 480.0, 480.0),
  ('oi009', 'o004', 'p007', 1, 68.0, 68.0),
  ('oi010', 'o005', 'p009', 1, 480.0, 480.0),
  ('oi011', 'o006', 'p007', 1, 68.0, 68.0),
  ('oi012', 'o007', 'p003', 1, 299.0, 299.0),
  ('oi013', 'o008', 'p001', 1, 199.0, 199.0),
  ('oi014', 'o009', 'p010', 1, 1299.0, 1299.0),
  ('oi015', 'o010', 'p004', 2, 158.0, 316.0),
  ('oi016', 'o010', 'p007', 2, 68.0, 136.0),
  ('oi017', 'o011', 'p001', 1, 199.0, 199.0),
  ('oi018', 'o012', 'p008', 1, 588.0, 588.0);

INSERT INTO login_logs (id, user_id, ip, user_agent, result, created_at) VALUES
  ('l001', 'u001', '115.190.20.11', 'Chrome 131 / macOS', 'success', '2026-12-08 21:10:02'),
  ('l002', 'u002', '117.136.8.44', 'Chrome 131 / Windows', 'success', '2026-12-09 09:02:44'),
  ('l003', 'u002', '117.136.8.44', 'Safari 18 / iOS', 'success', '2026-12-07 19:20:10'),
  ('l004', 'u004', '223.104.7.9', 'Chrome 130 / Windows', 'fail', '2025-11-20 11:44:58'),
  ('l005', 'u005', '115.190.20.31', 'Edge 120 / Windows', 'success', '2026-12-07 08:15:33'),
  ('l006', 'u006', '123.125.71.6', 'Chrome 131 / Android', 'success', '2026-12-09 10:20:11'),
  ('l007', 'u007', '39.144.22.18', 'Chrome 131 / Windows', 'success', '2026-12-05 20:01:09'),
  ('l008', 'u008', '120.36.14.77', 'Safari 17 / macOS', 'success', '2026-12-08 13:27:40'),
  ('l009', 'u009', '106.11.34.20', 'Chrome 131 / Windows', 'fail', '2026-12-01 16:40:02'),
  ('l010', 'u010', '111.202.98.5', 'Chrome 131 / Windows', 'success', '2026-12-09 07:44:52'),
  ('l011', 'u003', '58.213.14.9', 'Firefox 128 / Ubuntu', 'success', '2026-12-06 18:33:20'),
  ('l012', 'u001', '115.190.20.11', 'Chrome 131 / macOS', 'success', '2026-12-06 09:41:37');


-- 10. 支付流水：约束 + 定点金额 + 真日期 + 复合索引
CREATE TABLE payments (
  id TEXT PRIMARY KEY,
  order_id TEXT NOT NULL REFERENCES orders(id),
  channel TEXT NOT NULL,
  amount DECIMAL(12,2) NOT NULL CHECK (amount > 0),
  biz_date DATE NOT NULL,
  trace_no TEXT UNIQUE
);

-- 列表页永远是「按订单 + 渠道」等值查，所以建复合索引
CREATE INDEX pay_order_channel ON payments (order_id, channel);

INSERT INTO payments (id, order_id, channel, amount, biz_date, trace_no) VALUES
  ('pay001', 'o001', 'alipay',  598.00, '2026-12-01', 'T2026120100001'),
  ('pay002', 'o002', 'wechat',  899.00, '2026-12-01', 'T2026120100002'),
  ('pay003', 'o003', 'alipay',  158.00, '2026-12-02', 'T2026120200001'),
  ('pay004', 'o004', 'wechat', 2334.00, '2026-12-02', 'T2026120200002'),
  ('pay005', 'o005', 'alipay',  480.00, '2026-12-03', 'T2026120300001'),
  ('pay006', 'o006', 'wechat',  299.00, '2026-12-03', 'T2026120300002'),
  ('pay007', 'o007', 'alipay',  199.00, '2026-12-04', 'T2026120400001'),
  ('pay008', 'o008', 'wechat',  760.00, '2026-12-04', 'T2026120400002');

-- 11. 采集统计：ANALYZE 之后 EXPLAIN 才会显示真实行数估算
ANALYZE;
