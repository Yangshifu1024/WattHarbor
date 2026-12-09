import { Component, type ErrorInfo, type ReactNode } from 'react';
import { Button, Result, Space } from 'antd';

interface ErrorBoundaryProps {
  children: ReactNode;
  /** 路由或会话标识变化时自动重置错误边界，恢复正常渲染。 */
  resetKey?: string;
  title?: string;
  onHome?: () => void;
}

interface ErrorBoundaryState {
  error: Error | null;
}

/**
 * ErrorBoundary 捕获子树渲染异常并提供恢复出口，避免单页抛错导致整个后台白屏。
 */
export class ErrorBoundary extends Component<ErrorBoundaryProps, ErrorBoundaryState> {
  state: ErrorBoundaryState = { error: null };

  static getDerivedStateFromError(error: Error): ErrorBoundaryState {
    return { error };
  }

  componentDidCatch(error: Error, info: ErrorInfo) {
    console.error('[admin-web] render error captured by ErrorBoundary:', error, info.componentStack);
  }

  componentDidUpdate(prevProps: ErrorBoundaryProps) {
    if (this.state.error && prevProps.resetKey !== this.props.resetKey) {
      this.setState({ error: null });
    }
  }

  private handleReset = () => {
    this.setState({ error: null });
  };

  private handleHome = () => {
    this.setState({ error: null });
    if (this.props.onHome) {
      this.props.onHome();
    } else {
      window.location.assign(import.meta.env.BASE_URL || '/admin/');
    }
  };

  render() {
    if (!this.state.error) return this.props.children;
    return (
      <div className="page-container">
        <Result
          status="error"
          title={this.props.title || '页面渲染出现异常'}
          subTitle={this.state.error.message || '发生了未预期错误，请尝试重新加载或返回首页。'}
          extra={(
            <Space>
              <Button type="primary" onClick={this.handleReset}>重试</Button>
              <Button onClick={this.handleHome}>返回首页</Button>
            </Space>
          )}
        />
      </div>
    );
  }
}
