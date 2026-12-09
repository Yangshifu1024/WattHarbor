import { createContext, useContext, useEffect, useState, type ReactNode } from 'react';
import { session, type SessionSnapshot } from './session';

const SessionContext = createContext<SessionSnapshot>(session.getSnapshot());

export function SessionProvider({ children }: { children: ReactNode }) {
  const [snapshot, setSnapshot] = useState<SessionSnapshot>(() => session.getSnapshot());

  useEffect(() => {
    session.hydrate();
    void session.loadRuntimeConfig();
    return session.subscribe(setSnapshot);
  }, []);

  return <SessionContext.Provider value={snapshot}>{children}</SessionContext.Provider>;
}

export function useSession(): SessionSnapshot {
  return useContext(SessionContext);
}
