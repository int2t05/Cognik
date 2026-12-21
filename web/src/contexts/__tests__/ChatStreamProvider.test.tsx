import { act, renderHook } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { ChatStreamProvider, useChatStreamStore } from '@/contexts/ChatStreamProvider';
import { cancelGeneration } from '@/lib/api/chat';

vi.mock('@/lib/api/chat', () => ({
  streamUrl: (id: number) => `/threads/${id}/stream`,
  cancelGeneration: vi.fn(),
}));

const done = () => new Response('data: {"type":"done","seq":0}\n\n');

function pendingResponse() {
  let resolve!: (value: Response) => void;
  const response = new Promise<Response>((done) => { resolve = done; });
  return { response, resolve };
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.resetAllMocks();
});

it('按输入顺序处理同一会话的排队问题', async () => {
  const first = pendingResponse();
  const fetchMock = vi.fn<typeof fetch>()
    .mockReturnValueOnce(first.response)
    .mockImplementation(async () => done());
  vi.stubGlobal('fetch', fetchMock);
  const { result } = renderHook(useChatStreamStore, { wrapper: ChatStreamProvider });
  let sending!: Promise<number | null>;
  act(() => { sending = result.current.send(1, '第一条', 'token'); });
  await act(async () => {
    await result.current.send(1, '第二条', 'token');
    await result.current.send(1, '第三条', 'token');
  });
  expect(fetchMock).toHaveBeenCalledTimes(1);
  expect(result.current.getQueueCount(1)).toBe(2);
  await act(async () => { first.resolve(done()); await sending; });
  expect(fetchMock.mock.calls.map(([, init]) => JSON.parse(String(init?.body)).question))
    .toEqual(['第一条', '第二条', '第三条']);
  expect(result.current.getQueueCount(1)).toBe(0);
});

it('取消清理旧队列，取消请求完成后才发送新输入', async () => {
  const first = pendingResponse();
  const fetchMock = vi.fn<typeof fetch>()
    .mockReturnValueOnce(first.response)
    .mockImplementation(async () => done());
  vi.stubGlobal('fetch', fetchMock);
  let finishCancel!: () => void;
  vi.mocked(cancelGeneration).mockImplementation(() => new Promise<null>((resolve) => {
    finishCancel = () => resolve(null);
  }));
  const { result } = renderHook(useChatStreamStore, { wrapper: ChatStreamProvider });
  let sending!: Promise<number | null>;
  let cancelling!: Promise<void>;
  act(() => {
    result.current.setToken('token');
    sending = result.current.send(1, '正在回答', 'token');
  });
  await act(async () => { await result.current.send(1, '旧队列', 'token'); });
  act(() => { cancelling = result.current.cancel(1); });
  await act(async () => {
    first.resolve(done());
    await sending;
    await result.current.send(1, '新输入', 'token');
  });
  expect(fetchMock).toHaveBeenCalledTimes(1);
  expect(result.current.getQueue(1).map((item) => item.content)).toEqual(['新输入']);
  expect(result.current.getStream(1)?.messages[1].status).toBe('cancelled');
  await act(async () => { finishCancel(); await cancelling; });
  expect(fetchMock.mock.calls.map(([, init]) => JSON.parse(String(init?.body)).question))
    .toEqual(['正在回答', '新输入']);
});
