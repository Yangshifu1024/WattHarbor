export const apiBase: string = import.meta.env.VITE_API_BASE || '/api/v1';
export const developmentLogin: boolean = import.meta.env.VITE_LOGIN_MODE === 'development';
export const DEV_ACCOUNT_STORAGE_KEY = 'cp_development_account';
export const DEFAULT_DEV_ACCOUNT = 'tester-1';
