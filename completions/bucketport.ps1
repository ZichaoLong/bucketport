Register-ArgumentCompleter -Native -CommandName bucketport,bucketport.exe -ScriptBlock {
    param($wordToComplete, $commandAst, $cursorPosition)
    $prior = @()
    foreach ($element in ($commandAst.CommandElements | Select-Object -Skip 1)) {
        if ($element.Extent.EndOffset -ge $cursorPosition) { break }
        if ($element -is [System.Management.Automation.Language.StringConstantExpressionAst]) {
            $prior += $element.Value
        } else {
            $prior += $element.Extent.Text
        }
    }
    $prefix = $wordToComplete.TrimStart([char]34, [char]39)
    foreach ($item in (& bucketport __complete "@$prefix" @prior)) {
        $insert = $item
        if ($item -match '[^\w./:\\=-]') { $insert = "'" + $item.Replace("'", "''") + "'" }
        [System.Management.Automation.CompletionResult]::new($insert, $item, 'ParameterValue', $item)
    }
}
