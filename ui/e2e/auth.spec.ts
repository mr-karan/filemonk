import { test, expect } from '@playwright/test'
import { login, TEST_USER } from './helpers'

test.describe('Authentication', () => {
  test('shows the source repository and running version before and after sign-in', async ({ page }) => {
    const health = await page.request.get('/health')
    expect(health.ok()).toBeTruthy()
    const { version } = await health.json()
    expect(version).toBeTruthy()

    await page.goto('/login')
    const sourceInfo = page.locator('[data-cy="source-info"]')
    const source = sourceInfo.getByRole('link', { name: 'Source', exact: true })
    await expect(source).toBeInViewport()
    await expect(source).toHaveAttribute('href', 'https://github.com/mr-karan/filemonk')
    await expect(sourceInfo).toContainText(version)

    await login(page)
    await expect(source).toBeInViewport()
    await expect(source).toHaveAttribute('href', 'https://github.com/mr-karan/filemonk')
    await expect(sourceInfo).toContainText(version)
  })

  test('renders the sign-in form', async ({ page }) => {
    await page.goto('/login')

    await expect(page.locator('input[name="email"]')).toBeVisible()
    await expect(page.locator('input[name="password"]')).toBeVisible()
    await expect(page.getByRole('button', { name: /sign in/i })).toBeVisible()
  })

  test('the sign-in page offers no SSO button when no provider is configured', async ({ page }) => {
    await page.goto('/login')

    await expect(page.locator('[data-cy^="btn-sso-"]')).toHaveCount(0)
    await expect(page.locator('[data-cy="login-form"]')).toBeVisible()
  })

  test('the form works without JavaScript', async ({ browser }) => {
    // The whole point of server-rendering the login: it must not depend on
    // the bundle having loaded.
    const context = await browser.newContext({ javaScriptEnabled: false })
    const page = await context.newPage()

    await page.goto('/login')
    await page.fill('input[name="email"]', TEST_USER.email)
    await page.fill('input[name="password"]', TEST_USER.password)
    await page.click('button[type="submit"]')

    await expect(page).toHaveURL('/')
    // Matched on the page title specifically. A bare name match also hits the
    // "No projects yet" empty state, so the assertion passed only while the
    // database happened to hold projects left over from an earlier run.
    await expect(page.getByRole('heading', { name: /^Projects/, level: 1 })).toBeVisible()

    await context.close()
  })

  test('rejects wrong credentials without redirecting', async ({ page }) => {
    await page.goto('/login')
    await page.fill('input[name="email"]', TEST_USER.email)
    await page.fill('input[name="password"]', 'definitely-not-the-password')
    await page.click('button[type="submit"]')

    await expect(page.getByRole('alert')).toContainText(/incorrect/i)
    await expect(page).toHaveURL(/\/login/)
  })

  test('does not reveal whether an account exists', async ({ page }) => {
    await page.goto('/login')
    await page.fill('input[name="email"]', 'nobody-here@example.com')
    await page.fill('input[name="password"]', 'whatever')
    await page.click('button[type="submit"]')

    // Same wording as a wrong password for a real account.
    await expect(page.getByRole('alert')).toContainText(/incorrect email or password/i)
  })

  test('redirects anonymous visitors to the login page', async ({ page }) => {
    await page.goto('/tokens')
    await expect(page).toHaveURL(/\/login/)
  })

  test('returns to the requested page after signing in', async ({ page }) => {
    await page.goto('/tokens')
    await expect(page).toHaveURL(/next=/)

    await page.fill('input[name="email"]', TEST_USER.email)
    await page.fill('input[name="password"]', TEST_USER.password)
    await page.click('button[type="submit"]')

    await expect(page).toHaveURL('/tokens')
  })

  test('redirects an authenticated visitor away from sign-in', async ({ page }) => {
    await login(page)
    await page.goto('/login')

    await expect(page).toHaveURL('/')
    await expect(page.locator('[data-cy="login-form"]')).toHaveCount(0)
  })

  test('ignores an off-site redirect target', async ({ page }) => {
    await page.goto('/login?next=https://example.com/phish')
    await page.fill('input[name="email"]', TEST_USER.email)
    await page.fill('input[name="password"]', TEST_USER.password)
    await page.click('button[type="submit"]')

    await expect(page).toHaveURL('/')
  })

  test('offers a password reset exactly when mail can deliver one', async ({ page }) => {
    // Asserted as a relationship rather than against a fixed state, because
    // whether this instance has a relay is not this test's business and a
    // hardcoded expectation passes until somebody configures one.
    //
    // The invariant is the point: the endpoint existed for a while with no way
    // to reach it from the browser, so "password reset works" was true of the
    // server and false of the product. And offering a reset with no relay
    // sends somebody to wait for mail that cannot be sent.
    const caps = await page.request.get('/api/v1/auth/capabilities')
    const { data } = await caps.json()

    await page.goto('/login')
    const forgot = page.locator('[data-cy="btn-forgot"]')
    await expect(forgot).toHaveCount(data.password_reset ? 1 : 0)

    if (data.password_reset) {
      // The address carries across, so nobody types it twice.
      await page.fill('[data-cy="email"]', TEST_USER.email)
      await forgot.click()
      await expect(page.locator('[data-cy="reset-email"]')).toHaveValue(TEST_USER.email)

      // And there is a way back to signing in.
      await page.click('[data-cy="btn-back-to-login"]')
      await expect(page.locator('[data-cy="login-form"]')).toBeVisible()
    }

    // Signing in still works either way, which is the thing this page must
    // never lose.
    await page.fill('input[name="email"]', TEST_USER.email)
    await page.fill('input[name="password"]', TEST_USER.password)
    await page.click('[data-cy="btn-login"]')
    await expect(page).toHaveURL('/')
  })

  test('signing out clears the session', async ({ page }) => {
    await login(page)

    await page.click('[data-cy="user-menu"]')
    await page.click('[data-cy="btn-logout"]')
    await expect(page).toHaveURL(/\/login/)

    // The session cookie is gone, so a protected page bounces again.
    await page.goto('/')
    await expect(page).toHaveURL(/\/login/)
  })
})
