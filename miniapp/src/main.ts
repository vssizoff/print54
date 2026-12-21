import { createApp } from 'vue'
import App from './App.vue'
import './style.css'

window.Telegram?.WebApp?.ready?.()
window.Telegram?.WebApp?.expand?.()

createApp(App).mount('#app')
