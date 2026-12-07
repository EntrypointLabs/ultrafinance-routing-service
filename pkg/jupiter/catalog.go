// Static fallback catalog of Solana tokens the Jupiter spot venue trades against USDC: majors plus Backed xStocks.
// It is served at startup until the first live catalog fetch succeeds, and its tokens stay tradable after the live
// catalog passes JUPITER_CATALOG_MAX_AGE. Mints were checked on xstocks.com, Circle, Solana, Coinbase, Wormhole,
// Jupiter, Jito, Pyth and Raydium docs, and cross-checked against Jupiter's verified token data on 2026-12-06.

package jupiter

// USDCMint is the mint address of Circle's native USDC on Solana, the quote token for every pair.
const USDCMint = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"

// Token is one tradable Solana token: its ticker, name, mint address, decimals, whether it is crypto or a tokenized stock, and whether its mint carries Token-2022's Scaled UI Amount extension.
type Token struct {
	Symbol   string
	Name     string
	Mint     string
	Decimals int
	Kind     string
	ScaledUI bool
}

// scaled reports whether the token's amounts go through a Scaled UI Amount multiplier: every stock, and any other token whose mint was found to carry the extension.
func (t Token) scaled() bool { return t.Kind == KindStock || t.ScaledUI }

// defaultCatalog is the static fallback list of tokens the Jupiter venue offers against USDC.
var defaultCatalog = []Token{
	{Symbol: "SOL", Name: "Wrapped SOL", Mint: "So11111111111111111111111111111111111111112", Decimals: 9, Kind: "crypto"},
	{Symbol: "cbBTC", Name: "Coinbase Wrapped BTC", Mint: "cbbtcf3aa214zXHbiAZQwf4122FBYbraNdFqgw4iMij", Decimals: 8, Kind: "crypto"},
	{Symbol: "ETH", Name: "Ether (Wormhole Portal)", Mint: "7vfCXTUXx5WJV5JADk17DUJ4ksgau7utNKj4b963voxs", Decimals: 8, Kind: "crypto"},
	{Symbol: "JUP", Name: "Jupiter", Mint: "JUPyiwrYJFskUPiHa7hkeR8VUtAeFoSYbKedZNsDvCN", Decimals: 6, Kind: "crypto"},
	{Symbol: "BONK", Name: "Bonk", Mint: "DezXAZ8z7PnrnRJjz3wXBoRgixCa6xjnB7YaB1pPB263", Decimals: 5, Kind: "crypto"},
	{Symbol: "JTO", Name: "Jito", Mint: "jtojtomepa8beP8AuQc6eXt5FriJwfFMwQx2v2f9mCL", Decimals: 9, Kind: "crypto"},
	{Symbol: "PYTH", Name: "Pyth Network", Mint: "HZ1JovNiVvGrGNiiYvEozEVgZ58xaU3RKwX8eACQBCt3", Decimals: 6, Kind: "crypto"},
	{Symbol: "RAY", Name: "Raydium", Mint: "4k3Dyjzvzp8eMZWUXbBCjEvwSkkk59S5iCNLY3QrkX6R", Decimals: 6, Kind: "crypto"},
	{Symbol: "WIF", Name: "dogwifhat", Mint: "EKpQGSJtjMFqKZ9KQanSqYXRcF8fBopzLHYxdM65zcjm", Decimals: 6, Kind: "crypto"},
	{Symbol: "AAPLx", Name: "Apple xStock", Mint: "XsbEhLAtcf6HdfpFZ5xEMdqW8nfAvcsP5bdudRLJzJp", Decimals: 8, Kind: "stock"},
	{Symbol: "NVDAx", Name: "NVIDIA xStock", Mint: "Xsc9qvGR1efVDFGLrVsmkzv3qi45LTBjeUKSPmx9qEh", Decimals: 8, Kind: "stock"},
	{Symbol: "TSLAx", Name: "Tesla xStock", Mint: "XsDoVfqeBukxuZHWhdvWHBhgEHjGNst4MLodqsJHzoB", Decimals: 8, Kind: "stock"},
	{Symbol: "MSFTx", Name: "Microsoft xStock", Mint: "XspzcW1PRtgf6Wj92HCiZdjzKCyFekVD8P5Ueh3dRMX", Decimals: 8, Kind: "stock"},
	{Symbol: "GOOGLx", Name: "Alphabet xStock", Mint: "XsCPL9dNWBMvFtTmwcCA5v3xWPSMEBCszbQdiLLq6aN", Decimals: 8, Kind: "stock"},
	{Symbol: "AMZNx", Name: "Amazon.com xStock", Mint: "Xs3eBt7uRfJX8QUs4suhyU8p2M6DoUDrJyWBa8LLZsg", Decimals: 8, Kind: "stock"},
	{Symbol: "METAx", Name: "Meta xStock", Mint: "Xsa62P5mvPszXL1krVUnU5ar38bBSVcWAB6fmPCo5Zu", Decimals: 8, Kind: "stock"},
	{Symbol: "SPYx", Name: "SP500 xStock", Mint: "XsoCS1TfEyfFhfvj8EtZ528L3CaKBDBRqRapnBbDF2W", Decimals: 8, Kind: "stock"},
	{Symbol: "QQQx", Name: "Nasdaq xStock", Mint: "Xs8S1uUs1zvS2p7iwtsG3b6fkhpvmwz4GYU3gWAmWHZ", Decimals: 8, Kind: "stock"},
	{Symbol: "COINx", Name: "Coinbase xStock", Mint: "Xs7ZdzSHLU9ftNJsii5fCeJhoRWSC32SQGzGQtePxNu", Decimals: 8, Kind: "stock"},
	{Symbol: "MSTRx", Name: "MicroStrategy xStock", Mint: "XsP7xzNPvEHS1m6qfanPUGjNmdnmsLKEoNAnHjdxxyZ", Decimals: 8, Kind: "stock"},
	{Symbol: "HOODx", Name: "Robinhood xStock", Mint: "XsvNBAYkrDRNhA7wPHQfX3ZUXZyZLdnCQDfHZ56bzpg", Decimals: 8, Kind: "stock"},
	{Symbol: "CRCLx", Name: "Circle xStock", Mint: "XsueG8BtpquVJX9LVLLEGuViXUungE6WmK5YZ3p3bd1", Decimals: 8, Kind: "stock"},
	{Symbol: "AVGOx", Name: "Broadcom xStock", Mint: "XsgSaSvNSqLTtFuyWPBhK9196Xb9Bbdyjj4fH3cPJGo", Decimals: 8, Kind: "stock"},
	{Symbol: "AMDx", Name: "AMD xStock", Mint: "XsXcJ6GZ9kVnjqGsjBnktRcuwMBmvKWh8S93RefZ1rF", Decimals: 8, Kind: "stock"},
	{Symbol: "NFLXx", Name: "Netflix xStock", Mint: "XsEH7wWfJJu2ZT3UCFeVfALnVA6CP5ur7Ee11KmzVpL", Decimals: 8, Kind: "stock"},
	{Symbol: "PLTRx", Name: "Palantir xStock", Mint: "XsoBhf2ufR8fTyNSjqfU71DYGaE6Z3SUGAidpzriAA4", Decimals: 8, Kind: "stock"},
	{Symbol: "ORCLx", Name: "Oracle xStock", Mint: "XsjFwUPiLofddX5cWFHW35GCbXcSu1BCUGfxoQAQjeL", Decimals: 8, Kind: "stock"},
	{Symbol: "JPMx", Name: "JPMorgan Chase xStock", Mint: "XsMAqkcKsUewDrzVkait4e5u4y8REgtyS7jWgCpLV2C", Decimals: 8, Kind: "stock"},
	{Symbol: "LLYx", Name: "Eli Lilly xStock", Mint: "Xsnuv4omNoHozR6EEW5mXkw8Nrny5rB3jVfLqi6gKMH", Decimals: 8, Kind: "stock"},
	{Symbol: "Vx", Name: "Visa xStock", Mint: "XsqgsbXwWogGJsNcVZ3TyVouy2MbTkfCFhCGGGcQZ2p", Decimals: 8, Kind: "stock"},
	{Symbol: "MAx", Name: "Mastercard xStock", Mint: "XsApJFV9MAktqnAc6jqzsHVujxkGm9xcSUffaBoYLKC", Decimals: 8, Kind: "stock"},
	{Symbol: "GLDx", Name: "Gold xStock", Mint: "Xsv9hRk1z5ystj9MhnA7Lq4vjSsLwzL2nxrwmwtD3re", Decimals: 8, Kind: "stock"},
}
