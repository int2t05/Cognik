// 历史预览按需加载，提交恢复时保留用户确认的版本组合。
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { expect, it, vi } from 'vitest';
import { getRevisions, restoreRevision, resumeSourceChecks } from '@/lib/api/knowledge';
import { RevisionHistory } from './RevisionHistory';

vi.mock('next-intl', () => ({ useLocale: () => 'zh', useTranslations: () => (key: string) => key }));
vi.mock('@/lib/api/knowledge', () => ({ getRevisions: vi.fn(), restoreRevision: vi.fn(), resumeSourceChecks: vi.fn() }));

it('展开历史并确认后才按当前版本恢复', async () => {
  vi.mocked(getRevisions).mockResolvedValue({
    current_version: 9, has_more: false, checks_paused: false,
    entries: [{ version: 4, content: '历史正文', created_at: '2026-12-01T08:00:00Z' }],
  });
  vi.mocked(restoreRevision).mockResolvedValue(null);
  const refresh = vi.fn();
  render(<RevisionHistory id={17} canRestore refresh={refresh} />);
  expect(getRevisions).not.toHaveBeenCalled();
  fireEvent.click(screen.getByText('kb.revisionHistory'));
  fireEvent.click(await screen.findByText(/^v4 /));
  expect(getRevisions).toHaveBeenCalledWith(17, 0);
  expect(screen.getByText('历史正文')).toBeVisible();
  fireEvent.click(screen.getByText('kb.restoreRevision'));
  expect(restoreRevision).not.toHaveBeenCalled();
  fireEvent.click(await screen.findByText('common.confirm'));
  await waitFor(() => expect(refresh).toHaveBeenCalledOnce());
  expect(restoreRevision).toHaveBeenCalledWith(17, 4, 9);
});

it('仅在确认后重新调度当前版本并刷新暂停状态', async () => {
  const page = { current_version: 12, has_more: false, entries: [], checks_paused: true };
  vi.mocked(getRevisions).mockResolvedValueOnce(page).mockResolvedValue({ ...page, checks_paused: false });
  vi.mocked(resumeSourceChecks).mockResolvedValue(null);
  render(<RevisionHistory id={18} canRestore refresh={vi.fn()} />);
  fireEvent.click(screen.getByText('kb.revisionHistory'));
  fireEvent.click(await screen.findByText('kb.resumeChecks'));
  expect(resumeSourceChecks).not.toHaveBeenCalled();
  fireEvent.click(await screen.findByText('common.confirm'));
  await waitFor(() => expect(screen.queryByText('kb.checksPaused')).not.toBeInTheDocument());
  expect(resumeSourceChecks).toHaveBeenCalledWith(18, 12);
});
