/** 在真实浏览器中验证流式回复的重新连接与取消。 */
import { expect, test, type Page } from '@playwright/test';
import { loginAsAdmin } from './helpers';

const partialAnswer = '这是已收到的前半段，';
const fullAnswer = partialAnswer + '后半段已经到达。';

async function startStreaming(page: Page, question: string) {
  await loginAsAdmin(page, '/portal/chat');
  await page.getByRole('textbox', { name: '输入消息' }).fill(question);
  await page.getByRole('button', { name: '发送', exact: true }).click();
  await expect(page).toHaveURL(/\/portal\/chat\?sid=\d+$/);
  await expect(page.getByText(partialAnswer, { exact: true })).toBeVisible();
  return new URL(page.url()).searchParams.get('sid');
}

test.describe('可续传对话', () => {
  test.skip(process.env.PLAYWRIGHT_STREAM_FIXTURE !== '1', '需要隔离 API 的分段模型替身');

  test('刷新进行中的对话，续传同一轮并保留完整回复', async ({ page }) => {
    const threadId = await startStreaming(page, '浏览器断线续传验收');
    const streamPath = `/api/v1/portal/threads/${threadId}/stream`;
    const resumed = page.waitForResponse(response => {
      const url = new URL(response.url());
      return response.request().method() === 'GET' && url.pathname === streamPath &&
        url.searchParams.has('message_id');
    });
    await page.reload();
    const response = await resumed;
    expect(response.ok()).toBeTruthy();
    expect(response.headers()['content-type']).toContain('text/event-stream');
    await expect(page.getByText(fullAnswer, { exact: true })).toBeVisible();
    await expect(page.getByRole('button', { name: '有帮助', exact: true })).toHaveCount(1);

    await page.reload();
    await expect(page.getByText(fullAnswer, { exact: true })).toHaveCount(1);
    await expect(page.getByRole('button', { name: '有帮助', exact: true })).toHaveCount(1);
  });

  test('离开页面后回到进行中的对话，取消后刷新保留部分回复', async ({ page }) => {
    const threadId = await startStreaming(page, '浏览器取消生成验收');
    const threadPath = `/api/v1/portal/threads/${threadId}`;
    const navigation = page.getByRole('navigation');
    await navigation.getByRole('button', { name: '我的工单' }).click();
    await expect(page).toHaveURL(/\/portal\/tickets/);
    await navigation.getByRole('button', { name: '智能问答' }).click();
    await page.getByText('浏览器取消生成验收', { exact: true }).click();
    await expect(page).toHaveURL(new RegExp(`sid=${threadId}$`));
    await expect(page.getByText(partialAnswer, { exact: true })).toBeVisible();

    const cancelled = page.waitForResponse(response =>
      response.request().method() === 'POST' && new URL(response.url()).pathname === `${threadPath}/cancel`,
    );
    await page.getByRole('button', { name: '停止生成' }).click();
    expect((await (await cancelled).json()).code).toBe(0);

    // 等后台持久化取消状态，再验证重新加载展示数据库里的部分回复。
    const session = (await page.context().cookies()).find(cookie => cookie.name === 'access_token');
    expect(session).toBeDefined();
    const detailUrl = new URL(threadPath, page.url()).toString();
    await expect.poll(async () => {
      const detail = await page.request.get(detailUrl, { headers: { Authorization: `Bearer ${session?.value}` } });
      const { data } = await detail.json();
      return data?.messages.at(-1)?.status;
    }).toBe('cancelled');

    await page.reload();
    await expect(page.getByText('已停止', { exact: true })).toBeVisible();
    await expect(page.getByText(partialAnswer, { exact: true })).toBeVisible();
    await expect(page.getByRole('button', { name: '停止生成' })).toHaveCount(0);
  });
});
