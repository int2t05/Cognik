'use client';

import { useState } from 'react';
import { useTranslations } from 'next-intl';
import useSWR from 'swr';
import { toast } from 'sonner';
import { apiFetch, getBaseUrl } from '@/lib/api/client';

const base = '/api/v1/portal/knowledge-bases';
type Library = { id: number; name: string; scope: 'shared' | 'personal' | 'organization' };
type Asset = { id: string; name: string };

export function LibraryPanel({ token, start }: {
  token: string;
  start: (title: string, id: number) => Promise<number | null>;
}) {
  const t = useTranslations('chat');
  const [busy, setBusy] = useState(false);
  const { data: libraries, mutate } = useSWR([base, token], () => apiFetch<Library[]>(base));
  const personal = libraries?.find(lib => lib.scope === 'personal');
  const assets = personal ? `${base}/${personal.id}/assets` : '';
  const { data: files, mutate: refresh } = useSWR(assets ? [assets, token] : null, () => apiFetch<Asset[]>(assets));

  async function run(action: () => Promise<void>) {
    if (busy) return;
    setBusy(true);
    try { await action(); }
    catch { toast.error(t('spaceError')); }
    finally { setBusy(false); }
  }

  async function download(file: Asset) {
    const res = await fetch(`${getBaseUrl()}${assets}/${file.id}`, { headers: { Authorization: `Bearer ${token}` }, cache: 'no-store' });
    if (!res.ok || !res.headers.get('Content-Disposition')) throw new Error();
    const link = document.createElement('a');
    link.href = URL.createObjectURL(await res.blob());
    link.download = file.name;
    link.click();
    setTimeout(() => URL.revokeObjectURL(link.href), 30000);
  }

  return (
    <details className="mx-3 mb-2 max-h-[45vh] overflow-auto text-sm">
      <summary className="cursor-pointer py-1">{t('spaces')}</summary>
      <fieldset disabled={busy} className="flex flex-col gap-2 py-2">
        <p className="text-xs text-[var(--color-text-muted-48)]">{t('restricted')}</p>
        {libraries?.filter(lib => lib.scope !== 'shared').map(lib =>
          <button className="truncate rounded border p-2" key={lib.id} onClick={() => run(async () => {
            await start(lib.name, lib.id);
          })}>+ {lib.name}</button>
        )}
        {!personal ? <button onClick={() => run(async () => {
          await apiFetch(base + '/personal', { method: 'POST' });
          await mutate();
        })}>{t('personal')}</button> : <>
          <details>
            <summary className="cursor-pointer">{t('addNote')}</summary>
            <form className="flex flex-col gap-2 pt-2" onSubmit={event => {
              event.preventDefault();
              const form = event.currentTarget;
              void run(async () => {
                await apiFetch(`${base}/${personal.id}/notes`, { method: 'POST', body: JSON.stringify(Object.fromEntries(new FormData(form))) });
                form.reset();
                toast.success(t('savedNote'));
              });
            }}>
              <input required name="title" maxLength={255} placeholder={t('noteTitle')} className="rounded border p-1" />
              <textarea required name="content" placeholder={t('noteBody')} rows={5} className="rounded border p-1" />
              <button>{t('saveNote')}</button>
            </form>
          </details>
          <label className="cursor-pointer">{t('privateAsset')}
            <input type="file" className="sr-only" onChange={event => {
              const file = event.target.files?.[0];
              event.target.value = '';
              if (!file) return;
              void run(async () => {
                const body = new FormData();
                body.set('file', file);
                await apiFetch(assets, { method: 'POST', body });
                await refresh();
              });
            }} />
          </label>
          {files?.map(file => <button key={file.id} className="truncate text-left underline" onClick={() => run(() => download(file))}>{file.name}</button>)}
        </>}
      </fieldset>
    </details>
  );
}
