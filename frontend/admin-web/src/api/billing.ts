import { apiGet, apiPost } from './client';

export interface InvoiceItem {
  invoice_request_id: number;
  invoice_no: string;
  user_id: string;
  biz_type: string;
  biz_id: number;
  total_cents: number;
  invoice_type: string;
  title: string;
  tax_no: string | null;
  email: string | null;
  review_status: string;
  queue_review_status: string;
  queue_reject_reason: string | null;
  first_reviewer_id: string | null;
  second_reviewer_id: string | null;
  reject_reason: string | null;
  invoice_url: string | null;
  created_at: string;
}

export interface InvoiceListQuery {
  page: number;
  page_size: number;
  review_status?: string;
  keyword?: string;
}

export interface InvoiceListReply {
  items: InvoiceItem[];
  total: number;
  page?: number;
  page_size?: number;
}

export const listInvoices = (query: InvoiceListQuery, signal?: AbortSignal) =>
  apiGet<InvoiceListReply>('/api/v1/admin/billing/invoices', query as unknown as Record<string, unknown>, signal);

export const approveInvoice = (invoiceRequestID: number, invoiceUrl: string) =>
  apiPost<{ review_status?: string }>(`/api/v1/admin/billing/invoices/${invoiceRequestID}/approve`, {
    invoice_url: invoiceUrl,
  });

export const rejectInvoice = (invoiceRequestID: number, reason: string) =>
  apiPost(`/api/v1/admin/billing/invoices/${invoiceRequestID}/reject`, { reason });
