import { Component, type ReactNode } from 'react';

export class ErrorBoundary extends Component<{ children: ReactNode; fallback?: ReactNode }, { failed: boolean }> {
   state = { failed: false };

   static getDerivedStateFromError() {
      return { failed: true };
   }

   componentDidCatch(error: unknown) {
      console.error('Workbench ErrorBoundary caught error:', error);
   }

   render() {
      if (!this.state.failed) return this.props.children;
      if (this.props.fallback) return this.props.fallback;
      const chinese = document.documentElement.lang === 'zh-CN';
      return (
         <main className="mx-auto max-w-lg space-y-4 p-6">
            <p role="alert">{chinese ? '工作台遇到错误。请重新加载页面。' : 'The Workbench encountered an error. Reload the page to continue.'}</p>
            <button type="button" className="rounded border px-3 py-2" onClick={() => window.location.reload()}>
               {chinese ? '重新加载' : 'Reload page'}
            </button>
         </main>
      );
   }
}
