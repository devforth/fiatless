## Starting the application

Install dependencies:

```bash
npm ci
```

Migrate the database:

```bash
npm run migrate:local
```

Start the server:

```bash
npm run dev
```

## Deployment tips

You have Dockerfile ready for production deployment. You can test the build with:

```bash
docker build -t admin-app-image .
docker run -p 3500:3500 \
  -e ADMINFORTH_SECRET="$(openssl rand -hex 32)" \
  -e ADMINFORTH_BOOTSTRAP_EMAIL="owner@example.com" \
  -e ADMINFORTH_BOOTSTRAP_PASSWORD="$(openssl rand -base64 24)" \
  -v $(pwd)/db:/code/db admin-app-image
```

The bootstrap email and password are required only while `admin_users` is
empty. Store all three values in your secret manager; never commit them to an
environment file or reuse the generated bootstrap password.

To set non-sensitive environment variables in production, use `.env.prod` file.
For sensitive variables, use direct docker environment variables or secrets from your vault.

## Documentation

- [Customizing AdminForth Branding](https://adminforth.dev/docs/tutorial/Customization/branding/)
- [Custom Field Rendering](https://adminforth.dev/docs/tutorial/Customization/customFieldRendering/)
- [Hooks](https://adminforth.dev/docs/tutorial/Customization/hooks/)
- [Custom Pages](https://adminforth.dev/docs/tutorial/Customization/customPages/)
