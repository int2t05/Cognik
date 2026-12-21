/**
 * 数据看板 & 审计日志 API 集成测试。
 */
import { test, expect } from '@playwright/test';
import {
  API_URL,
  loginAsAdmin,
  getAuthHeaders,
  assertSuccess,
  assertError,
} from './helpers';

test.describe('数据看板 API', () => {
  let token = '';

  test.beforeAll(async ({ request }) => {
    const auth = await loginAsAdmin(request);
    token = auth.accessToken;
  });

  test('获取统计数据', async ({ request }) => {
    const res = await request.get(`${API_URL}/api/v1/admin/dashboard/stats`, {
      headers: getAuthHeaders(token),
    });
    const json = await assertSuccess(res);
    expect(json.data).toHaveProperty('today_tickets');
    expect(json.data).toHaveProperty('knowledge_count');
  });

  test('获取趋势数据', async ({ request }) => {
    const today = new Date().toISOString().slice(0, 10);
    const startDate = new Date(Date.now() - 30 * 86400000).toISOString().slice(0, 10);
    const res = await request.get(
      `${API_URL}/api/v1/admin/dashboard/trends?start_date=${startDate}&end_date=${today}`,
      { headers: getAuthHeaders(token) },
    );
    const json = await assertSuccess(res);
    expect(json.data).toHaveProperty('data_points');
    expect(Array.isArray(json.data.data_points)).toBe(true);
  });

  test('无 token 返回 401', async ({ request }) => {
    const res = await request.get(`${API_URL}/api/v1/admin/dashboard/stats`);
    await assertError(res, 10001, 401);
  });
});

test.describe('审计日志 API', () => {
  let token = '';

  test.beforeAll(async ({ request }) => {
    const auth = await loginAsAdmin(request);
    token = auth.accessToken;
  });

  test('获取审计日志列表', async ({ request }) => {
    const res = await request.get(
      `${API_URL}/api/v1/admin/audit-logs?page=1&page_size=10`,
      { headers: getAuthHeaders(token) },
    );
    const json = await assertSuccess(res);
    expect(Array.isArray(json.data)).toBe(true);
    expect(json).toHaveProperty('total');
  });

  test('审计日志分页', async ({ request }) => {
    const res = await request.get(`${API_URL}/api/v1/admin/audit-logs?page=1&page_size=5`, {
      headers: getAuthHeaders(token),
    });
    const body = await assertSuccess(res);
    // 审计日志 API 将分页信息放在顶层（total/page/page_size），data 为数组
    expect(body.total).toBeGreaterThanOrEqual(0);
    expect(body.page).toBe(1);
    expect(body.page_size).toBe(5);
  });

  test('按日期筛选', async ({ request }) => {
    const today = new Date().toISOString().slice(0, 10);
    const res = await request.get(
      `${API_URL}/api/v1/admin/audit-logs?page=1&page_size=10&date_from=${today}&date_to=${today}`,
      { headers: getAuthHeaders(token) },
    );
    await assertSuccess(res);
  });

  test('无 token 返回 401', async ({ request }) => {
    const res = await request.get(`${API_URL}/api/v1/admin/audit-logs?page=1`);
    await assertError(res, 10001, 401);
  });
});
