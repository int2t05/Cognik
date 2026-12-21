'use client';

import { useLocale, useTranslations } from 'next-intl';
import { useAuth } from '@/hooks/useAuth';
import useSWRInfinite from 'swr/infinite';
import { RotateCw } from 'lucide-react';
import { listThreadToolCalls, type ToolCallTracePage } from '@/lib/api/chat';
import { formatDate } from '@/lib/date';
import { IconButton } from '@/components/ui/icon-button';
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { InlineError } from '@/components/shared/InlineError';

export function ToolTraceDialog({ threadId, onClose }: { threadId: number; onClose: () => void }) {
  const t = useTranslations();
  const locale = useLocale();
  const { user } = useAuth();
  const { data, error, isLoading, isValidating, setSize, mutate } = useSWRInfinite<ToolCallTracePage>(
    (index, previous) => {
      const afterId = index === 0 ? 0 : previous?.next_after_id;
      return afterId == null || !user ? null : ['thread-tool-calls', threadId, afterId, user.id] as const;
    },
    ([, id, afterId]: readonly [string, number, number, number]) => listThreadToolCalls(id, afterId),
    { revalidateFirstPage: false, revalidateOnFocus: false },
  );
  const calls = data?.flatMap((page) => page.items) ?? [];
  const usage = data?.[0]?.model_usage;
  const hasMore = data?.at(-1)?.next_after_id != null;

  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose(); }}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>{t('chat.toolTrace')}</DialogTitle>
          <DialogDescription className="sr-only">{t('chat.toolTraceDescription')}</DialogDescription>
        </DialogHeader>
        {usage && (
          <section className="rounded-lg border border-[var(--color-hairline)] p-3 text-body">
            <div className="flex items-center justify-between gap-2">
              <strong>{t('chat.tokenUsage')}</strong>
              <span className="text-xs text-[var(--color-text-muted-48)]">
                {t('chat.usageReports', { calls: usage.calls, reports: usage.reported_calls, cache: usage.cache_reported_calls })}
              </span>
            </div>
            <dl className="mt-2 grid grid-cols-2 gap-2 sm:grid-cols-4">
              {([
                ['chat.tokenInput', usage.input_tokens, usage.reported_calls],
                ['chat.tokenOutput', usage.output_tokens, usage.reported_calls],
                ['chat.tokenHit', usage.cached_input_tokens, usage.cache_reported_calls],
                ['chat.tokenMiss', usage.uncached_input_tokens, usage.cache_reported_calls],
              ] as const).map(([label, value, reports]) => (
                <div key={label}>
                  <dt className="text-xs text-[var(--color-text-muted-48)]">{t(label)}</dt>
                  <dd className="font-medium tabular-nums">{reports ? value.toLocaleString(locale) : t('chat.noUsageReport')}</dd>
                </div>
              ))}
            </dl>
          </section>
        )}
        {error && <InlineError />}
        {calls.length > 0 ? (
          <ul className="max-h-[55vh] overflow-y-auto divide-y divide-[var(--color-hairline)]">
            {calls.map((call) => (
              <li key={call.id} className="grid grid-cols-[minmax(0,1fr)_auto] gap-2 px-1 py-3 text-caption">
                <div className="min-w-0">
                  <div className="break-words">{call.tool}</div>
                  {call.parent_invocation_id && (
                    <div className="text-[var(--color-text-muted-48)]">{t('chat.childToolCall')}</div>
                  )}
                </div>
                <div className="text-right">
                  <div>{t(`chat.toolStatus.${call.status}`)}</div>
                  <time dateTime={call.started_at} className="text-[var(--color-text-muted-48)]">
                    {formatDate(call.started_at, locale)}
                  </time>
                </div>
              </li>
            ))}
          </ul>
        ) : (
          !error && <p className="text-caption">{isLoading ? t('common.loading') : t('chat.noToolTrace')}</p>
        )}
        <DialogFooter>
          <IconButton variant="outline" disabled={isValidating} onClick={() => mutate()}>
            <RotateCw size={14} />
            {t('chat.refreshToolTrace')}
          </IconButton>
          {hasMore && (
            <IconButton disabled={isValidating} onClick={() => setSize((size) => size + 1)}>
              {t('chat.moreToolCalls')}
            </IconButton>
          )}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
