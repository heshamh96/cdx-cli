# Using your own app keys

## Google
1. In [Google Cloud Console](https://console.cloud.google.com), create a project and enable the **Google Drive API**.
2. Set up the OAuth consent screen (External) and publish it, otherwise sign-in expires after 7 days.
3. Create an OAuth client ID of type **Desktop app**.
4. `cdx login google --client-id ID --client-secret SECRET`

## Microsoft
1. In [Microsoft Entra](https://entra.microsoft.com), register an app that allows personal and work accounts.
2. Under Authentication, add the platform **Mobile and desktop applications** with the address `http://localhost`, and allow public client flows. No client secret is needed.
3. Under API permissions add these delegated Microsoft Graph permissions: `User.Read`, `Files.Read`, `Files.ReadWrite`, `Files.Read.All`, `Files.ReadWrite.All`, `Sites.Read.All` and `offline_access`.
4. `cdx login onedrive --client-id ID`
