import { useCallback, useEffect, useRef, useState } from 'react';
import { session } from '../api/session';

export interface OperationTicket {
  session: number;
}

/** 写操作的忙碌状态绑定发起时的会话代际；卸载或切换账号后丢弃旧响应。 */
export function useAsyncOperation(sessionGeneration: number) {
  const [busy, setBusy] = useState(false);
  const activeRef = useRef<OperationTicket | null>(null);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  useEffect(() => {
    if (activeRef.current && activeRef.current.session !== sessionGeneration) {
      activeRef.current = null;
      setBusy(false);
    }
  }, [sessionGeneration]);

  const begin = useCallback((): OperationTicket | null => {
    if (activeRef.current && activeRef.current.session === session.generation) return null;
    const ticket: OperationTicket = { session: session.generation };
    activeRef.current = ticket;
    setBusy(true);
    return ticket;
  }, []);

  const isVisible = useCallback(
    (ticket: OperationTicket): boolean =>
      mountedRef.current && ticket.session === session.generation && activeRef.current === ticket,
    [],
  );

  const finish = useCallback((ticket: OperationTicket): void => {
    if (activeRef.current !== ticket) return;
    activeRef.current = null;
    if (mountedRef.current) setBusy(false);
  }, []);

  return { busy, begin, isVisible, finish };
}
