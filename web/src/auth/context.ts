import { createContext } from "react";

export interface AuthContextValue {
  authenticated: boolean;
  token: string | undefined;
  userRoles: string[];
  persona: string;
  setPersona: (p: string) => void;
  logout: () => void;
  /** Where a person sees to their own password and two-step sign-in; none on a development stack. */
  signInSettings?: string;
}

export const AuthContext = createContext<AuthContextValue | null>(null);
