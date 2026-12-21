/** 验证从后台创建文档到发布和索引完成。 */
import { randomUUID } from 'node:crypto';
import { expect, test } from '@playwright/test';
import { loginAsAdmin } from '../helpers';

test('后台发布文档后完成索引，刷新保留正文与状态', async ({ page }) => {
  await loginAsAdmin(page, '/admin/knowledge');
  await page.getByRole('button', { name: '新建知识库', exact: true }).first().click();
  const dialog = page.getByRole('dialog');
  const name = `浏览器发布验收 ${randomUUID()}`;
  await dialog.getByRole('textbox', { name: '名称', exact: true }).fill(name);
  await dialog.getByRole('button', { name: '保存' }).click();
  await page.getByRole('button', { name: `打开知识库 ${name}` }).click();
  await page.getByRole('button', { name: '新建文章' }).click();

  const title = '项目归档检查';
  const body = '归档前核对项目资料清单中的文件名称与版本。';
  await page.getByRole('textbox', { name: '文章标题', exact: true }).fill(title);
  await page.getByRole('textbox', { name: '正文内容', exact: true }).fill(body);
  await page.getByRole('button', { name: '创建', exact: true }).click();
  await expect(page.getByRole('heading', { name: title })).toBeVisible();
  await page.getByRole('button', { name: '提交审核' }).click();
  await page.getByRole('button', { name: '通过', exact: true }).click();
  await page.getByRole('button', { name: '发布', exact: true }).click();

  const main = page.getByRole('main');
  await expect(main.getByText('已发布', { exact: true })).toBeVisible();
  await expect(main.getByText('已完成', { exact: true })).toBeVisible();
  await page.reload();
  await expect(main.getByText('已发布', { exact: true })).toBeVisible();
  await expect(main.getByText('已完成', { exact: true })).toBeVisible();
  await expect(main.getByText(body, { exact: true })).toBeVisible();
});
