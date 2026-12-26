<script setup lang="ts">
import { RouterLink } from 'vue-router'
import { useI18n, type TranslationKey } from '@/i18n'

const { t } = useI18n()
const tabs: { path: string; label: TranslationKey }[] = [
  { path: '/library', label: 'pg.historyChats' },
  { path: '/library/images', label: 'pg.historyImages' },
]
</script>

<template>
  <div class="library-tabs">
    <h2 class="header">{{ t('pg.history') }}</h2>
    <nav class="tabs" :aria-label="t('pg.history')">
      <RouterLink
        v-for="tab in tabs"
        :key="tab.path"
        :to="tab.path"
        ms-button
        class="ms-button-borderless"
        exact-active-class="ms-button-active"
        >{{ t(tab.label) }}</RouterLink
      >
    </nav>
  </div>
</template>

<style scoped>
.library-tabs {
  display: flex;
  flex-wrap: wrap;
  gap: 8px 16px;
  align-items: center;
}

.header {
  margin: 3px 0;
  font-family: var(--font-heading);
  font-size: 24px;
  font-weight: 600;
  line-height: 32px;
  white-space: nowrap;
}

.tabs {
  display: flex;
  gap: 4px;
}
</style>
