/** 验证普通成员提交、经授权团队人员处理，再由提交人回看。 */
import { randomUUID } from 'node:crypto';
import { expect, test } from '@playwright/test';
import { loginAsPortalUser } from '../helpers';

test('手工工单闭环按权限分配入口并保存处理结果', async ({ page, browser }) => {
  await loginAsPortalUser(page, '/portal/tickets/new');
  const title = `项目资料归档请求 ${randomUUID()}`;
  await page.getByRole('textbox', { name: '工单标题', exact: true }).fill(title);
  await page.getByRole('textbox', { name: '详细描述', exact: true }).fill('请核对项目资料目录中的归档记录。');
  await page.getByRole('textbox', { name: '联系电话', exact: true }).fill('13800008881');
  await page.getByRole('main').getByRole('button', { name: '提交工单' }).click();
  await expect(page).toHaveURL(/\/portal\/tickets$/);
  const ownTicket = page.getByRole('link', { name: title, exact: true });
  await expect(ownTicket).toBeVisible();
  const ticketPath = await ownTicket.getAttribute('href') ?? '';
  expect(ticketPath).toMatch(/^\/portal\/tickets\/\d+$/);

  await page.goto('/admin/tickets');
  await expect(page).toHaveURL(/\/portal\/chat$/);

  const operator = await browser.newContext({ baseURL: new URL(page.url()).origin, locale: 'zh-CN' });
  try {
    const workPage = await operator.newPage();
    await workPage.goto('/login');
    await workPage.getByLabel('用户名').fill(process.env.PLAYWRIGHT_OPERATOR_USERNAME || 'operator1');
    await workPage.getByLabel('密码', { exact: true }).fill('Operator@123');
    await workPage.getByRole('button', { name: '登录', exact: true }).click();
    await expect(workPage).toHaveURL(/\/admin\/tickets$/, { timeout: 5_000 });
    const navigation = workPage.getByRole('navigation');
    await expect(navigation.getByRole('button', { name: '工单管理', exact: true })).toBeVisible();
    await expect(navigation.getByRole('button', { name: '系统配置', exact: true })).toHaveCount(0);
    await workPage.getByRole('link', { name: title, exact: true }).click();
    await workPage.getByRole('button', { name: '开始处理' }).click();
    await workPage.getByText('处理中', { exact: true }).waitFor();
    const result = '已核对目录和归档记录。';
    await workPage.getByPlaceholder('可选：填写处理结果；索要补充时必填').fill(result);
    await workPage.getByRole('button', { name: '标记解决' }).click();
    await expect(workPage.getByText('已解决', { exact: true })).toBeVisible();

    await workPage.goto('/admin/config/system');
    await expect(workPage).toHaveURL(/\/portal\/chat$/);
    await page.goto(ticketPath);
    await expect(page.getByText('已解决', { exact: true })).toBeVisible();
    await expect(page.getByText(result, { exact: true })).toBeVisible();
  } finally {
    await operator.close();
  }
});
