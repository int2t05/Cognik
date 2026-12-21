'use client';
// Agent 对话页面 — 适配新 threads API + parts 模型 + 队列展示。

import { useState, useCallback, useRef, useEffect } from 'react';
import { useTranslations } from 'next-intl';
import { useAuth } from '@/hooks/useAuth';
import { useChatStreamStore, type ChatMessage } from '@/contexts/ChatStreamProvider';
import { LibraryPanel } from './LibraryPanel';
import { useChatSessions } from '@/hooks/useChatSessions';
import { ChatMessage as ChatMessageComponent } from '@/components/chat/ChatMessage';
import { ChatInput } from '@/components/chat/ChatInput';
import { ToolTraceDialog } from '@/components/chat/ToolTraceDialog';
import { IconButton } from '@/components/ui/icon-button';
import { Plus, MessageSquare, Trash2, Loader2, Clock, CornerUpLeft, Pencil, PanelLeftClose, PanelLeft, AlertTriangle, ListChecks } from 'lucide-react';
import { toast } from 'sonner';
import { translateError } from '@/lib/api/error';
import { setReplyFeedback, updateThread } from '@/lib/api/chat';
import type { Feedback } from '@/lib/types';
import { Dialog, DialogContent, DialogHeader, DialogTitle, DialogFooter } from '@/components/ui/dialog';

const emptyMessages: ChatMessage[] = [];

export default function ChatPage() {
  const t = useTranslations();
  const { token } = useAuth();
  const store = useChatStreamStore();
  const { setMessageFeedback } = store;
  const { threads, threadsLoading, sessionId, selectSession, createNewSession, removeSession, mutateThreads, loadingSession } = useChatSessions({ token });
  const [input, setInput] = useState('');
  const [sidebarOpen, setSidebarOpen] = useState(true);
  const [editingId, setEditingId] = useState<number | null>(null);
  const [editTitle, setEditTitle] = useState('');
  const [deleteId, setDeleteId] = useState<number | null>(null);
  const [traceThreadId, setTraceThreadId] = useState<number | null>(null);
  const messagesRef = useRef<HTMLDivElement>(null);
  const isNearBottomRef = useRef(true);

  const stream = sessionId ? store.getStream(sessionId) : undefined;
  const messages = stream?.messages ?? emptyMessages;
  const isStreaming = stream?.status === 'streaming';
  const queueCount = sessionId ? store.getQueueCount(sessionId) : 0;
  const queuedMessages = sessionId ? store.getQueue(sessionId) : [];

  // 滚动跟随：仅在用户靠近底部时自动滚到底（上滑阅读时不打断）
  const handleScroll = useCallback(() => {
    const el = messagesRef.current;
    if (!el) return;
    isNearBottomRef.current = el.scrollHeight - el.scrollTop - el.clientHeight < 120;
  }, []);

  useEffect(() => {
    const el = messagesRef.current;
    if (!el) return;
    el.addEventListener('scroll', handleScroll);
    return () => el.removeEventListener('scroll', handleScroll);
  }, [handleScroll]);

  useEffect(() => {
    if (messagesRef.current && isNearBottomRef.current) {
      messagesRef.current.scrollTop = messagesRef.current.scrollHeight;
    }
  }, [messages, isStreaming]);

  const handleSend = useCallback(async () => {
    const question = input.trim();
    if (!question) return;
    setInput('');
    isNearBottomRef.current = true;

    let sid = sessionId;
    if (!sid) {
      sid = await createNewSession(question.slice(0, 50));
      if (!sid) return;
    }
    store.send(sid, question, token || '', (err) => toast.error(err || t('chat.generationFailed')));
  }, [input, sessionId, createNewSession, store, token, t]);

  const handleStop = useCallback(() => {
    if (sessionId) store.cancel(sessionId);
  }, [sessionId, store]);

  const handleNewChat = useCallback(() => {
    selectSession(null);
  }, [selectSession]);

  const handleFeedback = useCallback(async (messageId: number, feedback: Feedback) => {
    if (!sessionId) return;
    try {
      await setReplyFeedback(sessionId, messageId, feedback);
      setMessageFeedback(sessionId, messageId, feedback);
    } catch (err) {
      toast.error(translateError(err, t, t('chat.feedbackFailed')));
    }
  }, [sessionId, setMessageFeedback, t]);

  const handleStartEdit = (id: number, title: string) => {
    setEditingId(id);
    setEditTitle(title);
  };

  const handleSaveEdit = async (id: number) => {
    const title = editTitle.trim();
    if (title) {
      try {
        await updateThread(id, title);
        mutateThreads();
      } catch (err) {
        toast.error(translateError(err, t, t('chat.renameFailed')));
      }
    }
    setEditingId(null);
  };

  const suggestions = [t('chat.suggestion1'), t('chat.suggestion2'), t('chat.suggestion3')];

  return (
    <div className="flex h-[calc(100vh-56px)]">
      {/* 侧边栏：线程列表（可收起） */}
      {sidebarOpen && (
        <div className="w-60 border-r border-[var(--color-hairline)] flex flex-col shrink-0">
          <div className="p-3 flex items-center gap-2">
            <IconButton
              variant="outline"
              className="flex-1 justify-start gap-2"
              onClick={handleNewChat}
            >
              <Plus size={16} /> {t('chat.newChat')}
            </IconButton>
            <IconButton label={t('chat.collapseSidebar')} onClick={() => setSidebarOpen(false)}>
              <PanelLeftClose size={16} />
            </IconButton>
          </div>
          {token && <LibraryPanel key={token} token={token} start={createNewSession} />}
          <div className="flex-1 overflow-y-auto px-2">
            {threadsLoading && (
              <div className="flex items-center justify-center py-8">
                <Loader2 size={20} className="animate-spin text-[var(--color-text-muted-48)]" />
              </div>
            )}
            {threads.map((th) => (
              <div
                key={th.id}
                className={`group flex items-center gap-2 px-2 py-2 rounded-md cursor-pointer text-[13px] mb-0.5 ${
                  sessionId === th.id ? 'bg-[var(--color-accent)]/10 text-[var(--color-ink)]' : 'text-[var(--color-text-muted-48)] hover:bg-[var(--color-canvas)]'
                }`}
                onClick={() => selectSession(th.id)}
              >
                <MessageSquare size={14} className="shrink-0" />
                {editingId === th.id ? (
                  <input
                    className="flex-1 bg-transparent border-b border-[var(--color-accent)] text-[13px] outline-none text-[var(--color-ink)]"
                    value={editTitle}
                    autoFocus
                    onClick={(e) => e.stopPropagation()}
                    onChange={(e) => setEditTitle(e.target.value)}
                    onBlur={() => handleSaveEdit(th.id)}
                    onKeyDown={(e) => {
                      if (e.key === 'Enter') handleSaveEdit(th.id);
                      if (e.key === 'Escape') setEditingId(null);
                    }}
                  />
                ) : (
                  <span className="truncate flex-1">{th.library_id ? '🔒 ' : ''}{th.title}</span>
                )}
                {editingId !== th.id && (
                  <div className="flex items-center gap-1 opacity-0 group-hover:opacity-100 transition-opacity">
                    <IconButton label={t('chat.rename')} size="icon-sm" onClick={(e) => { e.stopPropagation(); handleStartEdit(th.id, th.title); }}><Pencil size={12} /></IconButton>
                    <IconButton label={t('common.delete')} danger size="icon-sm" onClick={(e) => { e.stopPropagation(); setDeleteId(th.id); }}><Trash2 size={12} /></IconButton>
                  </div>
                )}
              </div>
            ))}
          </div>
        </div>
      )}

      {/* 主聊天区 */}
      <div className="flex-1 flex flex-col min-w-0">
        {!!threads.find(th => th.id === sessionId)?.library_id && <p className="px-4 py-2 text-xs text-center">{t('chat.restricted')}</p>}
        {(!sidebarOpen || sessionId) && (
          <div className="flex items-center gap-2 px-4 py-2 border-b border-[var(--color-hairline)]">
            {!sidebarOpen && (
              <IconButton label={t('chat.expandSidebar')} onClick={() => setSidebarOpen(true)}>
                <PanelLeft size={16} />
              </IconButton>
            )}
            {!sidebarOpen && sessionId && (
              <span className="text-[13px] text-[var(--color-text-muted-48)] truncate">
                {threads.find((th) => th.id === sessionId)?.title || t('chat.conversation')}
              </span>
            )}
            {sessionId && (
              <IconButton variant="ghost" size="sm" className="ml-auto" onClick={() => setTraceThreadId(sessionId)}>
                <ListChecks size={16} />
                {t('chat.toolTrace')}
              </IconButton>
            )}
          </div>
        )}

        {/* 消息列表 */}
        <div ref={messagesRef} className="flex-1 overflow-y-auto px-6 py-4">
          <div className="max-w-[900px] mx-auto">
            {loadingSession ? (
              <div className="flex items-center justify-center h-full">
                <Loader2 size={24} className="animate-spin text-[var(--color-text-muted-48)]" />
              </div>
            ) : messages.length === 0 ? (
              <div className="flex flex-col items-center justify-center h-full text-center">
                <div className="text-[var(--color-text-muted-48)] text-[15px] mb-4">{t('chat.welcome')}</div>
                <div className="flex flex-col gap-2">
                  {suggestions.map((s) => (
                    <button
                      key={s}
                      className="px-4 py-2 rounded-[var(--radius-lg)] border border-[var(--color-hairline)] text-[13px] text-[var(--color-text-muted-48)] hover:border-[var(--color-accent)] hover:text-[var(--color-accent)] transition-colors"
                      onClick={() => setInput(s)}
                    >
                      {s}
                    </button>
                  ))}
                </div>
              </div>
            ) : (
              messages.map((msg: ChatMessage, i: number) => (
                <ChatMessageComponent
                  key={msg.id}
                  message={msg}
                  isStreaming={isStreaming && i === messages.length - 1}
                  t={t}
                  onFeedback={handleFeedback}
                />
              ))
            )}
            {/* 排队中的消息（紧靠输入框上方，宽度一致） */}
            {queuedMessages.length > 0 && (
              <div className="max-w-[900px] mx-auto mb-2 space-y-1.5">
                {queuedMessages.map((qmsg, i) => (
                  <div key={qmsg.id} className="flex items-center gap-2 bg-zinc-100 dark:bg-zinc-800 rounded-[var(--radius-lg)] px-4 py-2 opacity-70">
                    <Clock size={13} className="shrink-0 animate-pulse text-[var(--color-text-muted-48)]" />
                    <span className="flex-1 text-[13px] text-[var(--color-ink)] truncate">{qmsg.content}</span>
                    <IconButton label={t('chat.cancelQueue')} size="icon-sm" onClick={() => {
                        const text = store.removeQueueItem(sessionId!, i);
                        if (text) setInput(text);
                      }}><CornerUpLeft size={14} /></IconButton>
                  </div>
                ))}
              </div>
            )}
          </div>
        </div>

        {/* 输入区 */}
        <div className="border-t border-[var(--color-hairline)] px-6 py-3">
          <div className="max-w-[900px] mx-auto">
            <ChatInput
              value={input}
              onChange={setInput}
              onSend={handleSend}
              onStop={handleStop}
              disabled={false}
              loading={false}
              streaming={isStreaming}
              queueCount={queueCount}
              placeholder={t('chat.inputPlaceholder')}
            />
          </div>
        </div>
      </div>

      {traceThreadId != null && traceThreadId === sessionId && (
        <ToolTraceDialog key={traceThreadId} threadId={traceThreadId} onClose={() => setTraceThreadId(null)} />
      )}

      {/* 删除确认弹窗（复用 shadcn Dialog 组件） */}
      <Dialog open={deleteId !== null} onOpenChange={(open) => { if (!open) setDeleteId(null); }}>
        <DialogContent showCloseButton={false} className="max-w-sm">
          <DialogHeader>
            <DialogTitle className="flex items-center gap-2 text-[15px]">
              <AlertTriangle size={18} className="text-amber-500" />
              {t('chat.confirmDeleteTitle')}
            </DialogTitle>
          </DialogHeader>
          <p className="text-[13px] text-[var(--color-text-muted-48)]">{t('chat.deleteMessage')}</p>
          <DialogFooter className="flex-row justify-end gap-2">

            <IconButton variant="destructive" size="sm" onClick={async () => {
              if (deleteId !== null) await removeSession(deleteId);
              setDeleteId(null);
            }}>
              <Trash2 size={14} className="mr-1" /> {t('common.delete')}
            </IconButton>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}
