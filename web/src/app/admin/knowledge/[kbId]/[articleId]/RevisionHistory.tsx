'use client';

import { useState } from 'react';
import useSWR from 'swr';
import { useLocale, useTranslations } from 'next-intl';
import { Loader2 } from 'lucide-react';
import { toast } from 'sonner';
import { Card } from '@/components/ui/card';
import { IconButton } from '@/components/ui/icon-button';
import { ConfirmDialog } from '@/components/shared/ConfirmDialog';
import { InlineError } from '@/components/shared/InlineError';
import { getRevisions, restoreRevision, resumeSourceChecks } from '@/lib/api/knowledge';
import { translateError } from '@/lib/api/error';
import { formatDate } from '@/lib/date';

// 按需读取快照，确认框绑定预览时的在线版本，避免后台刷新改变恢复目标。
export function RevisionHistory({ id, canRestore, refresh }: { id: number; canRestore: boolean; refresh: () => void }) {
  const t = useTranslations();
  const locale = useLocale();
  const [open, setOpen] = useState(false);
  const [pages, setPages] = useState([0]);
  const before = pages[pages.length - 1];
  const [target, setTarget] = useState<{ version?: number; current: number } | null>(null);
  const [saving, setSaving] = useState(false);
  const { data, error, mutate } = useSWR(open ? ['article-history', id, before] : null, () => getRevisions(id, before));

  async function confirmAction() {
    if (!target || saving || !canRestore) return;
    setSaving(true);
    try {
      if (target.version === undefined) {
        await resumeSourceChecks(id, target.current);
        toast.success(t('kb.checksScheduled'));
      } else {
        await restoreRevision(id, target.version, target.current);
        toast.success(t('kb.restored'));
      }
      setPages([0]);
    } catch (err) {
      toast.error(translateError(err, t, t('common.operationFailed')));
    } finally {
      setTarget(null);
      setSaving(false);
      refresh();
      void mutate();
    }
  }

  return (
    <Card className="mb-4">
      <details onToggle={event => setOpen(event.currentTarget.open)}>
        <summary className="cursor-pointer text-body font-medium">{t('kb.revisionHistory')}</summary>
        {error ? <InlineError /> : open && !data ? <Loader2 className="mt-3 animate-spin" /> : data && (
          <div className="mt-3 space-y-3">
            {data.checks_paused && (
              <div className="flex flex-wrap items-center gap-3 text-caption">
                <span>{t('kb.checksPaused')}</span>
                {canRestore && <IconButton variant="secondary" size="sm" disabled={saving} onClick={() => setTarget({ current: data.current_version })}>{t('kb.resumeChecks')}</IconButton>}
              </div>
            )}
            {data.entries.length === 0 && <p className="text-caption">{t('kb.revisionEmpty')}</p>}
            {data.entries.map(entry => (
              <details key={entry.version}>
                <summary className="cursor-pointer text-caption">v{entry.version} · {formatDate(entry.created_at, locale)}</summary>
                <pre className="my-3 max-h-96 overflow-auto whitespace-pre-wrap break-words text-body">{entry.content}</pre>
                {canRestore && <IconButton variant="secondary" size="sm" disabled={saving} onClick={() => setTarget({ version: entry.version, current: data.current_version })}>{t('kb.restoreRevision')}</IconButton>}
              </details>
            ))}
            {pages.length > 1 && <IconButton variant="ghost" size="sm" onClick={() => setPages(pages.slice(0, -1))}>{t('common.prevPage')}</IconButton>}
            {data.has_more && <IconButton variant="ghost" size="sm" onClick={() => setPages([...pages, data.entries[data.entries.length - 1].version])}>{t('common.nextPage')}</IconButton>}
          </div>
        )}
      </details>
      <ConfirmDialog open={!!target} onOpenChange={value => { if (!value && !saving) setTarget(null); }}
        title={t(target?.version === undefined ? 'kb.resumeChecks' : 'kb.restoreRevision')}
        message={target?.version === undefined ? t('kb.resumeChecksConfirm') : t('kb.restoreConfirm', { version: target.version })}
        onConfirm={confirmAction} loading={saving} danger={target?.version !== undefined} />
    </Card>
  );
}
