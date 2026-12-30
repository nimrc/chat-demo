import clsx from 'clsx'
import { useState } from 'react'
import { createPortal } from 'react-dom'
import { useTranslate } from '../../i18n/index.js'
import { getModelIcon, setSelectedModel, useModels } from '../../services/models.js'
import { useAnchoredPosition, useDismiss } from '../base/anchored.js'
import { IconCheckOutline16, IconChevronDownOutline14 } from '../base/icons.js'
import styles from './ModelSelector.module.css'

export const ModelSelector = ({ disabled = false }: { disabled?: boolean }) => {
  const t = useTranslate()
  const models = useModels((state) => state.models)
  const selectedModel = useModels((state) => state.selectedModel)
  const loading = useModels((state) => state.loading)
  const [open, setOpen] = useState(false)

  const options =
    models.length > 0
      ? models
      : selectedModel
        ? [{ id: selectedModel }]
        : []

  const { anchorRef, floatingRef, position } = useAnchoredPosition<
    HTMLButtonElement,
    HTMLDivElement
  >(open, { align: 'start', maxHeight: 320, minSpace: 160, measureKey: options.length })
  useDismiss(open, [anchorRef, floatingRef], () => setOpen(false), { captureEscape: true })

  const activeIcon = getModelIcon(selectedModel)

  return (
    <>
      <button
        ref={anchorRef}
        type="button"
        className={clsx(styles.trigger, open && styles.open)}
        aria-label={t('selectModel')}
        aria-haspopup="listbox"
        aria-expanded={open}
        disabled={disabled || (loading && options.length === 0)}
        onClick={() => setOpen((value) => !value)}
      >
        {activeIcon ? <img className={styles.icon} src={activeIcon} alt="" /> : null}
        <span className={styles.label}>
          {selectedModel || (loading ? t('loadingModels') : t('noModelsAvailable'))}
        </span>
        <span className={styles.arrow}>
          <IconChevronDownOutline14 />
        </span>
      </button>
      {open && !disabled && options.length > 0
        ? createPortal(
            <div
              ref={floatingRef}
              className={styles.menu}
              style={position ?? undefined}
              role="listbox"
              aria-label={t('selectModel')}
            >
              {options.map((model) => {
                const icon = getModelIcon(model.id)
                const selected = model.id === selectedModel
                return (
                  <div
                    key={model.id}
                    role="option"
                    aria-selected={selected}
                    className={styles.option}
                    onClick={() => {
                      setOpen(false)
                      setSelectedModel(model.id)
                    }}
                  >
                    <span className={styles.optionMain}>
                      {icon ? <img className={styles.icon} src={icon} alt="" /> : null}
                      <span className={styles.optionLabel}>{model.id}</span>
                    </span>
                    {selected ? <IconCheckOutline16 /> : null}
                  </div>
                )
              })}
            </div>,
            document.body
          )
        : null}
    </>
  )
}
