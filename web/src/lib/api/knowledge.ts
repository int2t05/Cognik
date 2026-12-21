import { apiFetch, apiFetchPage } from './client';
import { PAGE_SIZE } from './constants';

export interface KB { scope?: 'shared' | 'organization' | 'personal'; text_only: boolean; id: number; name: string; description: string; embedding_model: string; vector_dimension: number; article_count: number; created_at: string; }
export interface Article { id: number; title: string; content: string; source_type: number; status: number; tags: string[]; process_status: string; process_error: string; serving_previous_index: boolean; created_by_name: string; created_at: string; updated_at: string; }

// KB
export function getKBList(keyword?: string) {
  const url = keyword ? `/api/v1/admin/knowledge-bases?keyword=${encodeURIComponent(keyword)}` : '/api/v1/admin/knowledge-bases';
  return apiFetch<KB[]>(url);
}
export function createKB(data: Record<string, unknown>) { return apiFetch<{ id: number }>('/api/v1/admin/knowledge-bases', { method: 'POST', body: JSON.stringify(data) }); }
export function updateKB(id: number, data: Record<string, unknown>) { return apiFetch<null>(`/api/v1/admin/knowledge-bases/${id}`, { method: 'PUT', body: JSON.stringify(data) }); }
export function deleteKB(id: number) { return apiFetch<null>(`/api/v1/admin/knowledge-bases/${id}`, { method: 'DELETE' }); }

// 文章
export function getArticleList(kbId: number, page: number, status?: string, keyword?: string, sourceType?: number, processStatus?: string) {
  let url = `/api/v1/admin/knowledge-bases/${kbId}/articles?page=${page}&page_size=${PAGE_SIZE}`;
  if (status && status !== '-1') url += `&status=${status}`;
  if (keyword) url += `&keyword=${encodeURIComponent(keyword)}`;
  if (sourceType && sourceType > 0) url += `&source_type=${sourceType}`;
  if (processStatus) url += `&process_status=${encodeURIComponent(processStatus)}`;
  return apiFetchPage<Article>(url);
}
export function getArticle(id: number) { return apiFetch<Article>(`/api/v1/admin/articles/${id}`); }
export interface RevisionEntry { version: number; content: string; created_at: string; }
export function getRevisions(id: number, before: number) {
  return apiFetch<{ current_version: number; checks_paused: boolean; entries: RevisionEntry[]; has_more: boolean }>(`/api/v1/admin/articles/${id}/revisions?before=${before}`);
}
export function resumeSourceChecks(id: number, version: number) {
  return apiFetch<null>(`/api/v1/admin/articles/${id}/revisions/${version}/resume-checks`, { method: 'POST' });
}
export function restoreRevision(id: number, version: number, current: number) {
  return apiFetch<null>(`/api/v1/admin/articles/${id}/revisions/${version}/restore`, {
    method: 'POST', body: JSON.stringify({ expected_version: current }),
  });
}
export function createArticle(kbId: number, data: Record<string, unknown>) { return apiFetch<{ id: number }>(`/api/v1/admin/knowledge-bases/${kbId}/articles`, { method: 'POST', body: JSON.stringify(data) }); }
export function updateArticle(id: number, data: Record<string, unknown>) { return apiFetch<null>(`/api/v1/admin/articles/${id}`, { method: 'PUT', body: JSON.stringify(data) }); }
export function submitReview(id: number) { return apiFetch<null>(`/api/v1/admin/articles/${id}/submit-review`, { method: 'POST' }); }
export function reviewArticle(id: number, approved: boolean, review_comment?: string) { return apiFetch<null>(`/api/v1/admin/articles/${id}/review`, { method: 'POST', body: JSON.stringify({ approved, review_comment }) }); }
export function publishArticle(id: number) { return apiFetch<null>(`/api/v1/admin/articles/${id}/publish`, { method: 'POST' }); }
export function reindexArticle(id: number) { return apiFetch<null>(`/api/v1/admin/articles/${id}/reindex`, { method: 'POST' }); }
export function retryArticleIndex(kbId: number, id: number) { return apiFetch<null>(`/api/v1/admin/knowledge-bases/${kbId}/documents/${id}/retry`, { method: 'POST' }); }
export function disableArticle(id: number) { return apiFetch<null>(`/api/v1/admin/articles/${id}/disable`, { method: 'POST' }); }
export function enableArticle(id: number) { return apiFetch<null>(`/api/v1/admin/articles/${id}/enable`, { method: 'POST' }); }
export function deleteArticle(id: number) { return apiFetch<null>(`/api/v1/admin/articles/${id}`, { method: 'DELETE' }); }

// 上传配置
export interface UploadConfig {
  max_upload_size: number;
  allowed_types: string[];
  max_files: number;
}
export function getUploadConfig() {
  return apiFetch<UploadConfig>('/api/v1/config/upload');
}
