import React from 'react';
import ReactDOM from 'react-dom/client';
import { BrowserRouter } from 'react-router-dom';
import { App as AntApp } from 'antd';
import 'dayjs/locale/zh-cn';
import App from './App';
import { ErrorBoundary } from './components/ErrorBoundary';
import { AdminThemeProvider } from './context/AdminThemeContext';
import { AdminViewportProvider } from './context/AdminViewportContext';
import './index.css';

ReactDOM.createRoot(document.getElementById('root')!).render(
  <React.StrictMode>
    <AdminThemeProvider>
      <AdminViewportProvider>
        <AntApp>
          <ErrorBoundary title="管理后台页面出现异常">
            <BrowserRouter basename="/admin">
              <App />
            </BrowserRouter>
          </ErrorBoundary>
        </AntApp>
      </AdminViewportProvider>
    </AdminThemeProvider>
  </React.StrictMode>,
);
