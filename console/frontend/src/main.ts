// Design tokens first: every component reads its colours, type ramp and radii
// from these custom properties, so they must be defined before any component
// stylesheet is applied.
import './styles/tokens.css'

import { mount } from 'svelte'
import App from './App.svelte'
import { initWebVitals } from './lib/rum'

initWebVitals({
  VITE_RUM_SAMPLE_RATE: import.meta.env.VITE_RUM_SAMPLE_RATE as string | undefined,
  VITE_RUM_ENDPOINT: import.meta.env.VITE_RUM_ENDPOINT as string | undefined,
})

const app = mount(App, {
  target: document.getElementById('app')!,
})

export default app
