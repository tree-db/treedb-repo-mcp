import './styles/app.css';
import { createRoot } from 'react-dom/client';
import { AppShell } from './shell/AppShell';

const rootEl = document.getElementById('root');
if (rootEl) {
  createRoot(rootEl).render(<AppShell />);
}
