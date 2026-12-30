import { create } from 'zustand'
import { isManagedAuth } from '../../services/auth.js'
import { useSettings } from '../../services/settings.js'

/** 设置弹窗的分组：通用设置 / 数据管理 */
export type SettingsSection = 'general' | 'data'

export const useSettingsDialog = create(() => ({
  open: false,
  section: 'general' as SettingsSection,
}))

export const openSettings = (section: SettingsSection) =>
  useSettingsDialog.setState({ open: true, section })

export const closeSettings = () => useSettingsDialog.setState({ open: false })

/** 托管 SSO 模式下由服务端自动管理 API Key，无需弹窗填写；独立静态模式沿用原行为 */
export const ensureApiKey = () => {
  if (isManagedAuth() || useSettings.getState().apiKey) {
    return true
  }
  openSettings('data')
  return false
}
