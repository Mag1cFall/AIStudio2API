package camoufoxnative

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// termsTimeout 是在页面上走完条款同意的最长时间
	termsTimeout = time.Minute
	// onboardingStartSelector 是 onboarding 欢迎页的 Get started 按钮
	onboardingStartSelector = `ms-onboarding-welcome-screen button.get-started-button`
	// onboardingSkipSelector 是 onboarding 用途选择页的 Skip 按钮
	onboardingSkipSelector = `ms-intent-selection button.skip-button`
	// onboardingConsentSelector 是 onboarding 条款页的同意条款复选框（条款说明中的第一个复选框，第二个为邮件订阅）
	onboardingConsentSelector = `ms-onboarding-consent-screen ms-tos-disclaimer mat-checkbox`
	// onboardingContinueSelector 是 onboarding 条款页的 Continue 按钮
	onboardingContinueSelector = `ms-onboarding-consent-screen button.continue-button`
	// termsDialogConsentSelector 是条款对话框的同意条款复选框
	termsDialogConsentSelector = `ms-tos-dialog ms-tos-disclaimer mat-checkbox`
	// termsDialogSubmitSelector 是条款对话框的提交按钮
	termsDialogSubmitSelector = `ms-tos-dialog button[type=submit]`
)

// termsStepExpression 返回页面条款同意的下一步：start、skip、consent、continue、dialog-consent、dialog-submit，没有条款表单时为 done，界面过渡中为 busy
const termsStepExpression = `(() => {
  const ready = selector => {
    const node = document.querySelector(selector);
    return Boolean(node && node.checkVisibility({visibilityProperty: true}) && !node.disabled && node.getAttribute('aria-disabled') !== 'true' && !node.closest('[inert], .is-revealing'));
  };
  const unchecked = selector => { const box = document.querySelector(selector); return Boolean(box && box.checkVisibility({visibilityProperty: true}) && !box.querySelector('input')?.checked); };
  if (document.querySelector('ms-tos-dialog')) {
    if (unchecked(` + "`" + termsDialogConsentSelector + "`" + `)) return 'dialog-consent';
    return ready(` + "`" + termsDialogSubmitSelector + "`" + `) ? 'dialog-submit' : 'busy';
  }
  if (location.pathname !== '/onboarding') return 'done';
  if (document.querySelector('ms-onboarding-consent-screen')) {
    if (unchecked(` + "`" + onboardingConsentSelector + "`" + `)) return 'consent';
    return ready(` + "`" + onboardingContinueSelector + "`" + `) ? 'continue' : 'busy';
  }
  if (ready(` + "`" + onboardingSkipSelector + "`" + `)) return 'skip';
  if (ready(` + "`" + onboardingStartSelector + "`" + `)) return 'start';
  return 'busy';
})()`

// termsNoticeExpression 返回页面当前的轻提示文本
const termsNoticeExpression = `[...document.querySelectorAll('.mat-mdc-snack-bar-label, mat-snack-bar-container')].map(node => node.innerText.trim()).filter(Boolean).join(' ')`

// CompleteTerms 像用户一样在官网页面同意条款：onboarding 向导依次点 Get started、Skip、勾选同意条款并点 Continue，等页面离开 onboarding；条款对话框勾选同意条款后提交，等对话框关闭
// 页面应用自己取 proof、发送 AcceptTerms 并在页内更新日志上下文；提交后页面没有完成时返回页面的提示
func (worker *Worker) CompleteTerms(ctx context.Context) error {
	worker.lockInput()
	defer worker.unlockInput()
	worker.mu.Lock()
	contextID, closedErr := worker.contextID, error(nil)
	if worker.closed {
		closedErr = worker.closedErrorLocked()
	}
	worker.mu.Unlock()
	if closedErr != nil {
		return closedErr
	}
	ctx, cancel := context.WithTimeout(ctx, termsTimeout)
	defer cancel()
	unboost, err := worker.boostFrames(ctx)
	if err != nil {
		return err
	}
	defer unboost()
	submitted := false
	for {
		step, err := worker.client.evaluateString(ctx, contextID, termsStepExpression)
		if err != nil && !retryablePageEvaluation(err) {
			return fmt.Errorf("读取官网条款页面: %w", err)
		}
		selector, name := "", ""
		switch step {
		case "done":
			if submitted {
				return nil
			}
		case "start":
			selector, name = onboardingStartSelector, "官网 onboarding Get started 按钮"
		case "skip":
			selector, name = onboardingSkipSelector, "官网 onboarding Skip 按钮"
		case "consent":
			selector, name = onboardingConsentSelector+" .mdc-checkbox", "官网同意条款复选框"
		case "dialog-consent":
			selector, name = termsDialogConsentSelector+" .mdc-checkbox", "官网同意条款复选框"
		case "continue", "dialog-submit":
			if submitted {
				break
			}
			selector, name = onboardingContinueSelector, "官网条款 Continue 按钮"
			if step == "dialog-submit" {
				selector, name = termsDialogSubmitSelector, "官网条款提交按钮"
			}
			submitted = true
		}
		if selector != "" {
			if err := worker.click(ctx, contextID, selector, "", name, pointerMoveDuration); err != nil {
				return err
			}
		}
		if err := waitContext(ctx, 200*time.Millisecond); err != nil {
			if !errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			if !submitted {
				return errors.New("官网页面没有出现条款表单")
			}
			notice, _ := worker.client.evaluateString(context.WithoutCancel(ctx), contextID, termsNoticeExpression)
			return fmt.Errorf("官网没有完成条款同意: %s", strings.TrimSpace(notice))
		}
	}
}
