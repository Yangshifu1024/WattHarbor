const CATEGORY_LABELS = {
  rating: '评价',
  complaint: '投诉',
  suggestion: '建议',
};

const STATUS_LABELS = {
  pending: '待处理',
  processed: '已回复',
  closed: '已关闭',
};

function formatFeedbackTime(value) {
  if (!value) return '—';
  const date = new Date(value);
  return Number.isFinite(date.getTime()) ? date.toLocaleString('zh-CN', { hour12: false }) : '—';
}

function formatFeedback(item) {
  if (!item || typeof item !== 'object') return null;
  const rating = item.rating != null ? Number(item.rating) : null;
  return {
    ...item,
    id: item.id != null ? String(item.id) : '',
    ratingText: rating ? `${rating} 星` : '',
    categoryText: CATEGORY_LABELS[item.category] || item.category || '反馈',
    statusText: STATUS_LABELS[item.status] || item.status || '待处理',
    createdText: item.created_at ? formatFeedbackTime(item.created_at) : '',
    repliedText: item.replied_at ? formatFeedbackTime(item.replied_at) : '',
  };
}

module.exports = {
  CATEGORY_LABELS,
  STATUS_LABELS,
  formatFeedbackTime,
  formatFeedback,
};
