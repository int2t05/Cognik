'use client';
// ChatMessage — 消息渲染。
// switch(part.type) 分发到对应 part 组件。
// t 作为 prop 传入：locale 切换时 t 引用变化，触发 memo 重渲染（否则中文文案不刷新）。

import { memo, useState } from 'react';
import { Bot, User, AlertCircle, ThumbsUp, ThumbsDown } from 'lucide-react';
import type { ChatMessage as ChatMessageType, Feedback } from '@/lib/types';
import { IconButton } from '@/components/ui/icon-button';
import { TextPart } from './parts/TextPart';
import { ReasoningPart } from './parts/ReasoningPart';
import { ToolCallPart } from './parts/ToolCallPart';
import { ToolResultPart } from './parts/ToolResultPart';
import { SubAgentPart } from './parts/SubAgentPart';

type Translator = (key: string, values?: Record<string, string | number>) => string;

interface Props {
  message: ChatMessageType;
  isStreaming?: boolean;
  /** 翻译函数；locale 切换时引用变化，驱动 memo 重渲染 */
  t: Translator;
  onFeedback: (messageId: number, feedback: Feedback) => Promise<void>;
}

function ChatMessageBase({ message, isStreaming = false, t, onFeedback }: Props) {
  const [savingFeedback, setSavingFeedback] = useState(false);
  const isUser = message.role === 'user';
  const isError = message.status === 'error';
  const isCancelled = message.status === 'cancelled';
  const canRate = !isUser && message.status === 'done' && message.messageId != null;
  const rate = async (feedback: Feedback) => {
    if (message.messageId == null) return;
    setSavingFeedback(true);
    try {
      await onFeedback(message.messageId, message.feedback === feedback ? 0 : feedback);
    } finally {
      setSavingFeedback(false);
    }
  };

  return (
    <div className={`flex gap-3 mb-5 ${isUser ? 'justify-end' : 'justify-start'}`}>
      {!isUser && (
        <div className="w-8 h-8 rounded-full bg-[var(--color-accent)]/10 flex items-center justify-center shrink-0">
          <Bot size={16} className="text-[var(--color-accent)]" />
        </div>
      )}

      <div className={`px-4 py-3 text-body leading-relaxed ${
        isUser
          ? 'max-w-[70%] bg-zinc-200 dark:bg-zinc-700 text-[var(--color-ink)] rounded-[var(--radius-lg)] whitespace-pre-wrap'
          : 'w-full bg-[var(--color-canvas)] text-[var(--color-ink)] rounded-[var(--radius-lg)] border border-[var(--color-hairline)]'
      } ${isError ? 'border-red-300' : ''}`}>
        {/* parts 数组分发渲染 */}
        {(message.parts || []).map((part, i) => {
          const key = part.type === 'tool_call' || part.type === 'tool_result'
            ? `${part.type}-${part.id || i}`
            : `${part.type}-${i}`;
          switch (part.type) {
            case 'text':
              return <TextPart key={key} part={part} streaming={isStreaming} />;
            case 'reasoning':
              return <ReasoningPart key={key} part={part} streaming={isStreaming} />;
            case 'tool_call':
              // 子 Agent 委托（dispatch_subagent + research/coder）用 SubAgentPart 渲染
              if (part.label === 'dispatch_subagent' || part.label === 'research' || part.label === 'coder') {
                return <SubAgentPart key={key} part={part} isStreaming={isStreaming} />;
              }
              return <ToolCallPart key={key} part={part} />;
            case 'tool_result':
              return <ToolResultPart key={key} part={part} />;
            default:
              return null;
          }
        })}

        {/* 空消息 + streaming 时显示加载指示器 */}
        {(message.parts?.length ?? 0) === 0 && isStreaming && (
          <span className="inline-flex items-center gap-1 text-[13px] text-[var(--color-text-muted-48)]">
            <span className="w-1.5 h-1.5 rounded-full bg-[var(--color-accent)] animate-pulse" />
            <span className="w-1.5 h-1.5 rounded-full bg-[var(--color-accent)] animate-pulse" style={{ animationDelay: '200ms' }} />
            <span className="w-1.5 h-1.5 rounded-full bg-[var(--color-accent)] animate-pulse" style={{ animationDelay: '400ms' }} />
          </span>
        )}

        {/* 错误状态 */}
        {isError && (
          <div className="flex items-center gap-1.5 text-red-500 text-[13px] mt-2 pt-2 border-t border-red-200">
            <AlertCircle size={14} />
            <span>{message.error || t('chat.generationFailed')}</span>
          </div>
        )}

        {/* 取消状态 */}
        {isCancelled && (
          <div className="text-[13px] text-[var(--color-text-muted-48)] mt-2 pt-2 border-t border-[var(--color-hairline)]">
            {t('chat.stopped')}
          </div>
        )}
        {canRate && (
          <div className="mt-2 flex gap-1">
            <IconButton size="icon-sm" label={t('chat.helpful')} aria-pressed={message.feedback === 1}
              disabled={savingFeedback} className="aria-pressed:text-[var(--color-accent)]" onClick={() => rate(1)}>
              <ThumbsUp size={14} />
            </IconButton>
            <IconButton size="icon-sm" label={t('chat.unhelpful')} aria-pressed={message.feedback === 2}
              disabled={savingFeedback} className="aria-pressed:text-[var(--color-accent)]" onClick={() => rate(2)}>
              <ThumbsDown size={14} />
            </IconButton>
          </div>
        )}
      </div>

      {isUser && (
        <div className="w-8 h-8 rounded-full bg-[var(--color-hairline)] flex items-center justify-center shrink-0">
          <User size={16} className="text-[var(--color-text-muted-48)]" />
        </div>
      )}
    </div>
  );
}

export const ChatMessage = memo(ChatMessageBase);
