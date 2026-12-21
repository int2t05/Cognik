// 从当前工作树启动独立开发进程，不写入 .env，不修改默认 Compose 项目。
import { execFileSync, spawnSync } from 'node:child_process';
import { createHash, randomBytes } from 'node:crypto';
import { realpathSync } from 'node:fs';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';

const [action, ...args] = process.argv.slice(2);
if (!['up', 'down', 'server', 'web', 'test'].includes(action)) {
  throw new Error('用法: node deploy/worktree.mjs up|down|server|web|test [Go 测试选项]');
}

const root = realpathSync(execFileSync('git', ['rev-parse', '--show-toplevel'], { encoding: 'utf8' }).trim());
const id = createHash('sha256').update(root).digest('hex').slice(0, 12);
const project = `cognik-wt-${id}`;
const data = join(root, '.cognik', 'worktree');
const testDB = `cognik_scope_${id}`;
const slot = Number(process.env.COGNIK_WORKTREE_SLOT ?? (parseInt(id, 16) % 10000));
if (!Number.isInteger(slot) || slot < 0 || slot >= 10000) throw new Error('工作树编号范围为 0 到 9999');
const api = 12000 + slot;
const web = 22000 + slot;

// 固定配置文件和项目名，避免读取其他工作树的 Compose 配置。
function compose(...command) {
  const file = fileURLToPath(new URL('./worktree.yml', import.meta.url));
  return execFileSync('docker', ['compose', '-p', project, '-f', file, ...command],
    { cwd: root, encoding: 'utf8', stdio: ['ignore', 'pipe', 'inherit'] }).trim();
}

if (action === 'down') {
  compose('down');
  process.exit(0);
}
if (action === 'up') compose('up', '-d', '--wait', 'postgres');
const endpoint = compose('port', 'postgres', '5432');
const port = /^127\.0\.0\.1:(\d+)$/.exec(endpoint)?.[1];
if (!port) throw new Error('无法定位本工作树的 PostgreSQL，请先执行 up');
console.log(JSON.stringify({ project, api, web, port, testDB, data }));
if (action === 'up') process.exit(0);

const env = {
  ...process.env,
  COGNIK_DATABASE_HOST: '127.0.0.1', COGNIK_DATABASE_PORT: port,
  COGNIK_DATABASE_USER: 'cognik', COGNIK_DATABASE_PASSWORD: 'cognik_dev',
  COGNIK_DATABASE_DBNAME: 'cognik', COGNIK_DATABASE_SSLMODE: 'disable',
  COGNIK_SERVER_PORT: String(api), NEXT_PUBLIC_API_URL: `http://127.0.0.1:${api}`,
  COGNIK_DATA_ROOT: data, COGNIK_AGENT_DB: join(data, 'agent.db'),
  COGNIK_STORAGE_DRIVER: 'local', COGNIK_STORAGE_LOCAL_BASE_DIR: join(data, 'storage'),
  COGNIK_MEMORY_STORAGE_ROOT: join(data, 'memory'), COGNIK_LOG_DIR: join(data, 'logs'),
  // 开发令牌仅在当前后端进程内有效，避免跨环境复用。
  COGNIK_JWT_SECRET: randomBytes(32).toString('hex'), COGNIK_RERANK_ENABLED: 'false',
  COGNIK_VAULT_ROOT: '', COGNIK_VAULT_WRITE: '0',
};

// 子进程退出码直接传递给调用方，测试只允许连接工作树的临时库。
function run(dir, program, command) {
  const result = spawnSync(program, command, { cwd: join(root, dir), env, stdio: 'inherit' });
  if (result.error) throw result.error;
  process.exitCode = result.status ?? 1;
}

if (action === 'test') {
  const pg = ['exec', '-T', 'postgres'];
  const exists = compose(...pg, 'psql', '-U', 'cognik', '-d', 'postgres', '-Atc',
    `SELECT 1 FROM pg_database WHERE datname = '${testDB}'`);
  if (!exists) compose(...pg, 'createdb', '-U', 'cognik', testDB);
  Object.assign(env, {
    TEST_DB_HOST: '127.0.0.1', TEST_DB_PORT: port, TEST_DB_NAME: testDB,
    TEST_DB_USER: 'cognik', TEST_DB_PASSWORD: 'cognik_dev', TEST_DB_SSLMODE: 'disable',
    COGNIK_API_TEST_DB: testDB, COGNIK_API_TEST_PORT: port,
  });
  run('server', 'go', ['test', '-tags=integration', '-p', '1', '-count=1',
    './cmd/...', './internal/...', './test/...', ...args]);
} else if (action === 'server') {
  run('server', 'go', ['run', './cmd']);
} else {
  run('web', process.execPath, ['node_modules/next/dist/bin/next', 'dev', '-p', String(web)]);
}
