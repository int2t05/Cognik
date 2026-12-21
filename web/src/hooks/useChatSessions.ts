/**
 * useChatSessions — Agent 对话线程列表 CRUD + URL 同步。
 * 适配新 threads API（SQLite store）+ parts 模型。
 */

import { useState, useCallback, useEffect, useRef } from 'react';
import { useSearchParams, useRouter } from 'next/navigation';
import { useTranslations } from 'next-intl';
import useSWR from 'swr';
import { listThreads, getThreadDetail, deleteThread, createThread } from '@/lib/api/chat';
import { useChatStreamStore } from '@/contexts/ChatStreamProvider';
import { parseThreadMessage } from '@/lib/reducer';
import { toast } from 'sonner';
import { translateError } from '@/lib/api/error';

interface UseChatSessionsOptions {
  token: string | null;
}

export function useChatSessions({ token }: UseChatSessionsOptions) {
  const t = useTranslations();
  const router = useRouter();
  const searchParams = useSearchParams();
  const store = useChatStreamStore();

  // 线程列表
  const { data: threads, isLoading: threadsLoading, mutate: mutateThreads } = useSWR(
    token ? ['threads', token] : null,
    () => listThreads(),
    { revalidateOnFocus: false },
  );

  const [sessionId, setSessionId] = useState<number | null>(() => {
    const sid = searchParams.get('sid');
    return sid ? Number(sid) : null;
  });
  const sessionIdRef = useRef<number | null>(sessionId);

  useEffect(() => { sessionIdRef.current = sessionId; }, [sessionId]);

  const selectSession = useCallback((id: number | null) => {
    sessionIdRef.current = id;
    setSessionId(id);
    if (id) {
      router.push(`/portal/chat?sid=${id}`);
    } else {
      router.push('/portal/chat');
    }
  }, [router]);

  // URL 参数同步
  useEffect(() => {
    const sid = searchParams.get('sid');
    if (sid) {
      const id = Number(sid);
      if (id !== sessionIdRef.current) {
        sessionIdRef.current = id;
        setSessionId(id);
      }
    } else {
      // URL 无 sid → 回到新对话状态
      if (sessionIdRef.current !== null) {
        sessionIdRef.current = null;
        setSessionId(null);
      }
    }
  }, [searchParams]);

  // token 同步到 store
  useEffect(() => {
    store.setToken(token);
  }, [token, store]);

  // 等待令牌恢复后再加载线程，按会话与令牌隔离请求状态。
  const { data: detail, isLoading: loadingSession } = useSWR(
    token && sessionId && !threadsLoading && !store.getStream(sessionId)?.messages.length
      ? ['thread-detail', sessionId, token] as const
      : null,
    ([, id]) => getThreadDetail(id),
    { revalidateOnFocus: false },
  );

  // 避免历史详情覆盖已开始接收的流式消息。
  useEffect(() => {
    if (!detail || !sessionId || !token || sessionIdRef.current !== sessionId) return;
    if (store.getStream(sessionId)?.messages.length) return;
    const messages = detail.messages.map(parseThreadMessage);
    store.setMessages(sessionId, messages);
    const last = messages.at(-1);
    if (last?.role === 'assistant' && last.status === 'streaming' && last.messageId) {
      store.resume(sessionId, last.messageId, token);
    }
  }, [detail, sessionId, store, token]);

  const createNewSession = useCallback(async (title?: string, libraryId = 0) => {
    try {
      const thread = await createThread(title, libraryId);
      if (!thread) return null;
      mutateThreads();
      selectSession(thread.id);
      return thread.id;
    } catch (err) {
      toast.error(translateError(err, t, t('chat.createSessionFailed')));
      return null;
    }
  }, [mutateThreads, selectSession, t]);

  const removeSession = useCallback(async (id: number) => {
    try {
      await deleteThread(id);
      mutateThreads();
      if (sessionIdRef.current === id) {
        setSessionId(null);
        router.push('/portal/chat');
      }
    } catch (err) {
      toast.error(translateError(err, t, t('chat.deleteSessionFailed')));
    }
  }, [mutateThreads, router, t]);

  return {
    threads: threads ?? [],
    threadsLoading,
    sessionId,
    selectSession,
    createNewSession,
    removeSession,
    loadingSession,
    mutateThreads,
  };
}
