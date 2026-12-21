/** 门户问答覆盖直接提问、流式答复和新会话。 */
import { test, expect } from '@playwright/test';
import { loginAsAdmin } from '../helpers';

test('直接向 Agent 提问并收到完整答复', async ({ page }) => {
  test.setTimeout(75_000);
  await loginAsAdmin(page, '/portal/chat');

  const input = page.getByRole('textbox', { name: '输入消息' });
  const send = page.getByRole('button', { name: '发送' });
  await expect(send).toBeDisabled();
  const question = '如何整理团队的项目资料？';
  await input.fill(question);
  const streamRequest = page.waitForRequest(request =>
    request.method() === 'POST' && /\/api\/v1\/portal\/threads\/\d+\/stream$/.test(new URL(request.url()).pathname),
  );
  await send.click();
  const request = await streamRequest;
  if (process.env.PLAYWRIGHT_EXPECT_SAME_ORIGIN === '1') {
    expect(new URL(request.url()).origin).toBe(new URL(page.url()).origin);
  }

  await expect(page.getByText(question, { exact: true }).last()).toBeVisible();
  await expect(page.getByRole('button', { name: '有帮助', exact: true })).toBeVisible({ timeout: 60_000 });
  const expectedAnswer = process.env.PLAYWRIGHT_EXPECTED_ANSWER;
  if (expectedAnswer) {
    await expect(page.getByText(expectedAnswer, { exact: true })).toBeVisible();
  }

  await page.getByRole('button', { name: '新对话' }).click();
  await expect(input).toHaveValue('');
  await expect(page.getByRole('button', { name: '有帮助', exact: true })).toHaveCount(0);
});
