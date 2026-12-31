import { PencilIcon } from '@primer/octicons-react'
import { Button, Dialog, type DialogHeaderProps } from '@primer/react'
import { useState } from 'react'
import { useRefreshLock } from '../../app/live'
import { Box, BoxBody, BoxHeader } from '../../components/Box'
import { Form, SubmitButton } from '../../components/Form'
import { useT } from '../../i18n/locale'
import type { FormState } from '../../lib/envelope'
import { FormAlert, ScopeFields, TextField, settingsCss } from './common'
import { RefPolicyField } from './RefPolicyField'
import type { EnvView, ScopePage } from './schemas'
import css from '../settings_scope.module.css'

function RulesDialogHeader({ dialogLabelId, title, onClose }: DialogHeaderProps) {
  return (
    <Dialog.Header>
      <div className={css.dialogHeaderInner}>
        <h2 id={dialogLabelId} className={css.dialogTitle}>
          {title}
        </h2>
        <Dialog.CloseButton
          onClose={() => onClose('close-button')}
          onKeyDown={(e) => {
            if (e.key === 'Escape') {
              e.stopPropagation()
              onClose('escape')
            }
          }}
        />
      </div>
    </Dialog.Header>
  )
}

export function ScopeRules({ p, env, form }: { p: ScopePage; env: EnvView; form: FormState }) {
  const t = useT()
  const [open, setOpen] = useState(() => Boolean(form?.Failed))
  useRefreshLock(open)

  return (
    <>
      <Box as="section" aria-labelledby="rules-title">
        <BoxHeader id="rules-title" title={t('scope.rules')}>
          <Button type="button" size="small" leadingVisual={PencilIcon} onClick={() => setOpen(true)}>
            {t('scope.editRules')}
          </Button>
        </BoxHeader>
        <BoxBody className={css.rules}>
          <dl className={settingsCss.kv}>
            <dt>{t('envRules.refs')}</dt>
            <dd>
              {env.ref_policy.length > 0 ? (
                <span className={css.chips}>
                  {env.ref_policy.map((ref) => (
                    <code key={ref} className={css.chip}>
                      {ref}
                    </code>
                  ))}
                </span>
              ) : (
                <span className={css.muted}>{t('scope.refsAny')}</span>
              )}
            </dd>
            <dt>{t('scope.publishTo')}</dt>
            <dd>
              {env.allowed_publish_repos.length > 0 ? (
                <span className={css.chips}>
                  {env.allowed_publish_repos.map((repo) => (
                    <code key={repo} className={css.chip}>
                      {repo}
                    </code>
                  ))}
                </span>
              ) : (
                <span className={css.muted}>{t('scope.publishSource')}</span>
              )}
            </dd>
          </dl>
        </BoxBody>
      </Box>

      {open && (
        <Dialog
          title={t('scope.editRules')}
          renderHeader={RulesDialogHeader}
          onClose={() => setOpen(false)}
          width="large"
        >
          <div className={css.dialogBody}>
            <Form action="/settings/environments" className={settingsCss.form} aria-label={t('scope.editRules')}>
              <ScopeFields account={p.Account} repo={p.Repo} env={p.Env} />
              <input type="hidden" name="name" value={env.name} />
              <FormAlert form={form} />
              <RefPolicyField form={form} />
              <TextField
                form={form}
                name="allowed_publish_repos"
                label={t('envRules.publish')}
                caption={t('envRules.publishCaption')}
              />
              <div className={css.dialogFooter}>
                <Button type="button" onClick={() => setOpen(false)}>
                  {t('form.cancel')}
                </Button>
                <SubmitButton variant="primary">{t('scope.saveRules')}</SubmitButton>
              </div>
            </Form>
          </div>
        </Dialog>
      )}
    </>
  )
}
