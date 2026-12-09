const CATEGORY_LABELS: Record<string, string> = {
  rating: '评价',
  complaint: '投诉',
  suggestion: '建议',
};

const STATUS_LABELS: Record<string, string> = {
  pending: '待处理',
  processed: '已回复',
  closed: '已关闭',
};

export function feedbackCategoryLabel(category: string | null | undefined): string {
  return CATEGORY_LABELS[category || ''] || category || '反馈';
}

export function feedbackStatusLabel(status: string | null | undefined): string {
  return STATUS_LABELS[status || ''] || status || '待处理';
}

export function formatFeedbackTime(value: string | null | undefined): string {
  if (!value) return '—';
  const date = new Date(value);
  return Number.isFinite(date.getTime()) ? date.toLocaleString('zh-CN', { hour12: false }) : '—';
}
