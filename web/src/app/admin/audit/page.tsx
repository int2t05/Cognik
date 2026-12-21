'use client';
import useSWR from 'swr';
import { useState } from 'react';
import { useTranslations, useLocale } from 'next-intl';
import { getAuditLogs, batchDeleteAuditLogs, type AuditLogItem } from '@/lib/api/audit';
import { useBatchSelection } from '@/hooks/useBatchSelection';
import { PageTitle } from '@/components/shared/PageTitle';
import { DataTable } from '@/components/ui/data-table';
import { DataTablePagination } from '@/components/ui/data-table-pagination';
import { ConfirmDialog } from '@/components/shared/ConfirmDialog';
import { BatchSelectHeader, BatchSelectRow, BatchSelectToolbar } from '@/components/chat/BatchSelectCheckbox';
import { ListSearchInput } from '@/components/shared/ListSearchInput';
import { TableFilterHeader, type TableFilterOption } from '@/components/shared/TableFilterHeader';
import { formatDate } from '@/lib/date';
import { toast } from 'sonner';
import { EmptyState } from '@/components/shared/EmptyState';
import { InlineError } from '@/components/shared/InlineError';
import { ScrollText } from 'lucide-react';

/** 审计对象类型 → i18n 键；未知类型原样显示 */
const AUDIT_TYPE_KEYS: Record<string, string> = {
  user: 'audit.typeUser',
  role: 'audit.typeRole',
  knowledge_article: 'audit.typeArticle',
  knowledge_base: 'audit.typeKb',
  ticket: 'audit.typeTicket',
  config: 'audit.typeConfig',
  llm_config: 'audit.typeLlm',
};

const CONFIG_ACTION_KEYS: Record<string, string> = {
  'config.update.requested': 'audit.configUpdateRequested',
  'config.update.applied': 'audit.configUpdateApplied',
  'config.update.failed': 'audit.configUpdateFailed',
};

/** 仅展示配置审计详情中的配置项名称。 */
function configSetting(item: AuditLogItem): string | undefined {
  try {
    const detail: unknown = JSON.parse(item.detail);
    if (detail && typeof detail === 'object' && 'key' in detail && typeof detail.key === 'string') {
      return detail.key;
    }
  } catch {
    return;
  }
}

export default function AuditLogPage() {
  const t = useTranslations();
  const locale = useLocale();
  const [page, setPage] = useState(1);
  const [keyword, setKeyword] = useState('');
  const [targetType, setTargetType] = useState('');
  const { data, error, mutate } = useSWR(`audit-${page}-${keyword}-${targetType}`, () => getAuditLogs({ page, page_size: 10, keyword, target_type: targetType }), { keepPreviousData: true });

  const items = data?.items || [];
  const batch = useBatchSelection({
    items,
    batchDeleteFn: batchDeleteAuditLogs,
    onMutate: () => mutate(),
    onError: (msg) => toast.error(msg),
  });

  const typeLabel = (key: string) => AUDIT_TYPE_KEYS[key] ? t(AUDIT_TYPE_KEYS[key]) : key;
  const typeOptions: TableFilterOption<string>[] = [
    { value: '', label: t('common.all') },
    ...Object.keys(AUDIT_TYPE_KEYS).map((value) => ({ value, label: typeLabel(value) })),
  ];

  const hasFilters = targetType !== '' || keyword !== '';
  const clearFilters = () => { setTargetType(''); setKeyword(''); setPage(1); };

  return (
    <div className="min-w-0 overflow-hidden">
      <div className="flex items-center gap-2 mb-5">
        <PageTitle className="mb-0">{t('audit.title')}</PageTitle>
        <ListSearchInput value={keyword} onDebouncedChange={(v) => { setKeyword(v); setPage(1); }} placeholder={t('audit.searchPlaceholder')} />
        <BatchSelectToolbar selectedCount={batch.selectedIds.size} onDelete={() => batch.setConfirmDelete(true)} onCancel={batch.clearSelection} />
      </div>
      {error && <InlineError />}
      {!error && data?.items?.length === 0 ? (
        <EmptyState icon={<ScrollText size={40} />} title={hasFilters ? t('audit.noMatch') : t('audit.empty')} description={hasFilters ? t('ticket.adjustFilters') : t('audit.emptyDesc')} onClearFilters={hasFilters ? clearFilters : undefined} />
      ) : (
        <>
          <DataTable
            columns={[
              { id: '_check', meta: { width: '40px' }, header: () => <BatchSelectHeader items={items} selectedIds={batch.selectedIds} onToggleSelect={batch.toggleSelect} onSelectAll={batch.selectAll} />, cell: ({ row }) => <BatchSelectRow row={row.original} selectedIds={batch.selectedIds} onToggleSelect={batch.toggleSelect} /> },
              {
                accessorKey: 'operator_name',
                meta: { width: '88px' },
                header: t('audit.colOperator'),
                cell: ({ row }) => row.original.operator_name || `#${row.original.operator_id}`,
              },
              {
                accessorKey: 'action',
                meta: { width: '240px' },
                header: t('common.actions'),
                cell: ({ row }) => {
                  const item = row.original;
                  const label = CONFIG_ACTION_KEYS[item.action];
                  const setting = label ? configSetting(item) : undefined;
                  return (
                    <div className="text-caption">
                      <div>{label ? t(label) : item.action}</div>
                      {setting && <div className="break-all text-[var(--color-text-muted-48)]">{setting}</div>}
                    </div>
                  );
                },
              },
              { accessorKey: 'target_type', meta: { width: '96px' }, header: () => <TableFilterHeader label={t('audit.colTargetType')} value={targetType} options={typeOptions} onChange={(v) => { setTargetType(v); setPage(1); }} />, cell: ({ row }) => <span className="text-caption">{typeLabel(row.original.target_type)}</span> },
              { accessorKey: 'ip_address', meta: { width: '120px' }, header: t('audit.colIp') },
              { accessorKey: 'created_at', meta: { width: '120px' }, header: t('audit.colTime'), cell: ({ row }) => formatDate(row.original.created_at, locale) },
            ]}
            data={items} loading={!data && !error}
          />
          {data && <DataTablePagination page={page} pageSize={10} total={data.total} onChange={setPage} />}
        </>
      )}
      <ConfirmDialog open={batch.confirmDelete} onOpenChange={batch.setConfirmDelete}
        title={t('audit.batchDeleteTitle')}
        message={t('audit.batchDeleteMessage', { count: batch.selectedIds.size })}
        onConfirm={async () => { await batch.handleBatchDelete(); toast.success(t('common.deleted')); }} loading={batch.deleting} danger confirmLabel={t('common.delete')} />
    </div>
  );
}
